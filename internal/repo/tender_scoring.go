package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Optional weighted scoring of an RFQ's quotes (plan 3.3).
//
// The weights (price, delivery, quality, technical; percent, adding to 100) are
// set before the closing date and locked from it. The winner need not be the
// top score, but the award still needs its justification. Delivery, quality
// and technical are scored by a person; the price score is worked out from the
// quoted prices, lowest = 100, and so exists only once the quotes are open: on
// a sealed RFQ, until then, no price, price score, total or ranking is
// returned, so a score cannot be used to read a price.

// ScoreWeights are the percentages of each criterion.
type ScoreWeights struct {
	Price     float64 `json:"price"`
	Delivery  float64 `json:"delivery"`
	Quality   float64 `json:"quality"`
	Technical float64 `json:"technical"`
}

type weighted struct {
	name   string
	weight float64
}

// manual lists the criteria a person scores, in a fixed order.
func (w ScoreWeights) manual() []weighted {
	return []weighted{{"delivery", w.Delivery}, {"quality", w.Quality}, {"technical", w.Technical}}
}

func (w ScoreWeights) valid() error {
	for _, v := range []float64{w.Price, w.Delivery, w.Quality, w.Technical} {
		if v < 0 || v > 100 {
			return fmt.Errorf("%w: each weight is a percentage from 0 to 100", ErrInvalidArgument)
		}
	}
	if math.Abs(w.Price+w.Delivery+w.Quality+w.Technical-100) > 0.001 {
		return fmt.Errorf("%w: the weights must add up to 100", ErrInvalidArgument)
	}
	return nil
}

// QuoteScore is one quote's scores. Nil = not scored (or, for price and total,
// not yet visible).
type QuoteScore struct {
	QuoteID   string   `json:"quoteId"`
	VendorID  string   `json:"vendorId"`
	Delivery  *float64 `json:"delivery"`
	Quality   *float64 `json:"quality"`
	Technical *float64 `json:"technical"`
	Price     *float64 `json:"price"`
	Total     *float64 `json:"total"`
	// Missing names the weighted criteria still to be scored by a person.
	Missing []string `json:"missing"`
	// Rank is 1 for the highest total, once every quote has one and the quotes
	// are open.
	Rank *int `json:"rank"`
}

// RfqScoring is an RFQ's scoring set-up and where it stands.
type RfqScoring struct {
	RfqID   string        `json:"rfqId"`
	Weights *ScoreWeights `json:"weights"`
	// Locked: the weights can no longer change (closing date passed, or the
	// RFQ is closed for evaluation).
	Locked bool `json:"locked"`
	// Open: the quotes are open, so price scores and totals are shown.
	Open   bool         `json:"open"`
	Quotes []QuoteScore `json:"quotes"`
}

func (st rfqState) scoringLocked(now time.Time) bool {
	if rfqEvaluationStatus(st.status) {
		return true
	}
	dl := rfqDeadline(st.due)
	return dl != nil && !now.Before(*dl)
}

func loadWeights(ctx context.Context, q querier, rfqID string) (*ScoreWeights, error) {
	var raw []byte
	if err := q.QueryRow(ctx, `SELECT score_weights FROM rfqs WHERE id::text = $1`, rfqID).Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var w ScoreWeights
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	return &w, nil
}

// SetRfqScoring sets the weights, or clears them with nil. Refused from the
// closing date on.
func (p *Procurement) SetRfqScoring(ctx context.Context, rfqID string, w *ScoreWeights, actor string) (*RfqScoring, error) {
	if w != nil {
		if err := w.valid(); err != nil {
			return nil, err
		}
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	st, err := loadRfqState(ctx, tx, rfqID, true)
	if err != nil {
		return nil, err
	}
	if st.scoringLocked(time.Now().UTC()) {
		return nil, refuse(ErrConflict, "The scoring weights are locked: the closing date has passed.")
	}
	var raw any
	detail := "scoring weights cleared"
	if w != nil {
		b, _ := json.Marshal(w)
		raw = string(b)
		detail = fmt.Sprintf("scoring weights set: price %g, delivery %g, quality %g, technical %g", w.Price, w.Delivery, w.Quality, w.Technical)
	}
	if _, err := tx.Exec(ctx, `UPDATE rfqs SET score_weights = $2::jsonb WHERE id::text = $1`, st.id, raw); err != nil {
		return nil, err
	}
	if w == nil {
		if _, err := tx.Exec(ctx, `DELETE FROM rfq_scores WHERE quote_id IN (SELECT id FROM rfq_quotes WHERE rfq_id::text = $1)`, st.id); err != nil {
			return nil, err
		}
	}
	if err := p.auditTx(ctx, tx, actor, "rfq.scoring", st.id, detail); err != nil {
		return nil, err
	}
	out, err := p.computeScoring(ctx, tx, st, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// ScoreInput is a person's scores for one quote; nil leaves a criterion alone.
type ScoreInput struct {
	QuoteID   string
	Delivery  *float64
	Quality   *float64
	Technical *float64
}

// SetRfqScores records the evaluators' scores (0 to 100) for the criteria a
// person judges. The weights must be set first. Nothing price-related is
// returned while the RFQ is sealed.
func (p *Procurement) SetRfqScores(ctx context.Context, rfqID string, in []ScoreInput, actor string) (*RfqScoring, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	st, err := loadRfqState(ctx, tx, rfqID, true)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(strings.TrimSpace(st.status), "awarded") || strings.EqualFold(strings.TrimSpace(st.status), "cancelled") {
		return nil, refuse(ErrConflict, fmt.Sprintf("RFQ %s is already %s.", st.title, st.status))
	}
	w, err := loadWeights(ctx, tx, st.id)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, refuse(ErrConflict, "Set the scoring weights before scoring the quotes.")
	}
	for _, s := range in {
		var one string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM rfq_quotes WHERE id::text = $1 AND rfq_id::text = $2`, strings.TrimSpace(s.QuoteID), st.id).Scan(&one); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, refuse(ErrInvalidArgument, "A score names a quote that is not on this RFQ.")
			}
			return nil, err
		}
		for _, c := range []struct {
			crit string
			v    *float64
		}{{"delivery", s.Delivery}, {"quality", s.Quality}, {"technical", s.Technical}} {
			crit, v := c.crit, c.v
			if v == nil {
				continue
			}
			if *v < 0 || *v > 100 {
				return nil, refuse(ErrInvalidArgument, "A score is a number from 0 to 100.")
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO rfq_scores (quote_id, criterion, score, scored_by) VALUES ($1::uuid, $2, $3, $4)
				ON CONFLICT (quote_id, criterion) DO UPDATE SET score = EXCLUDED.score, scored_by = EXCLUDED.scored_by, scored_at = NOW()`,
				one, crit, money(*v), auditOr(actor)); err != nil {
				return nil, err
			}
		}
	}
	// No scores or quote in the audit line: it is read by buyers, and a score
	// is not a price, but a count is enough to say that it happened.
	if err := p.auditTx(ctx, tx, actor, "rfq.scores", st.id, fmt.Sprintf("scores recorded for %d quote(s)", len(in))); err != nil {
		return nil, err
	}
	out, err := p.computeScoring(ctx, tx, st, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// GetRfqScoring reads the scoring set-up and scores.
func (p *Procurement) GetRfqScoring(ctx context.Context, rfqID string) (*RfqScoring, error) {
	st, err := loadRfqState(ctx, p.pool, rfqID, false)
	if err != nil {
		return nil, err
	}
	return p.computeScoring(ctx, p.pool, st, time.Now().UTC())
}

// computeScoring builds the scoring view. A sealed RFQ's view has no price,
// price score, total or rank.
func (p *Procurement) computeScoring(ctx context.Context, q querier, st rfqState, now time.Time) (*RfqScoring, error) {
	w, err := loadWeights(ctx, q, st.id)
	if err != nil {
		return nil, err
	}
	open := !st.sealedAt(now)
	out := &RfqScoring{RfqID: st.id, Weights: w, Locked: st.scoringLocked(now), Open: open, Quotes: []QuoteScore{}}
	quotes, err := loadQuotes(ctx, q, st.id, "")
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `
		SELECT s.quote_id::text, s.criterion, s.score::float8 FROM rfq_scores s
		JOIN rfq_quotes rq ON rq.id = s.quote_id WHERE rq.rfq_id::text = $1`, st.id)
	if err != nil {
		return nil, err
	}
	manual := map[string]map[string]float64{}
	for rows.Next() {
		var id, crit string
		var v float64
		if err := rows.Scan(&id, &crit, &v); err != nil {
			rows.Close()
			return nil, err
		}
		if manual[id] == nil {
			manual[id] = map[string]float64{}
		}
		manual[id][crit] = v
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Price score: the lowest quoted total, in base currency, is 100.
	base := map[string]float64{}
	lowest := -1.0
	if open && w != nil {
		for _, qt := range quotes {
			if qt.Amount == nil {
				continue
			}
			f, ok, err := fxRateToBaseQ(ctx, q, qt.Currency)
			if err != nil {
				return nil, err
			}
			if !ok {
				f = 1
			}
			b := *qt.Amount * f
			base[qt.ID] = b
			if b > 0 && (lowest < 0 || b < lowest) {
				lowest = b
			}
		}
	}
	for _, qt := range quotes {
		qs := QuoteScore{QuoteID: qt.ID, VendorID: qt.VendorID, Missing: []string{}}
		pick := func(crit string) *float64 {
			if v, ok := manual[qt.ID][crit]; ok {
				return &v
			}
			return nil
		}
		qs.Delivery, qs.Quality, qs.Technical = pick("delivery"), pick("quality"), pick("technical")
		if w != nil {
			for _, c := range w.manual() {
				if c.weight > 0 && pick(c.name) == nil {
					qs.Missing = append(qs.Missing, c.name)
				}
			}
			if open && w.Price > 0 && lowest > 0 && base[qt.ID] > 0 {
				ps := lowest / base[qt.ID] * 100
				qs.Price = &ps
			}
			if open && len(qs.Missing) == 0 && (w.Price == 0 || qs.Price != nil) {
				t := 0.0
				if qs.Price != nil {
					t += w.Price * *qs.Price
				}
				for _, c := range w.manual() {
					if v := pick(c.name); v != nil {
						t += c.weight * *v
					}
				}
				t = math.Round(t) / 100 // hundredths
				qs.Total = &t
			}
		}
		out.Quotes = append(out.Quotes, qs)
	}
	// Rank by total once every quote has one.
	all := len(out.Quotes) > 0
	for _, qs := range out.Quotes {
		if qs.Total == nil {
			all = false
		}
	}
	if all {
		for i := range out.Quotes {
			r := 1
			for j := range out.Quotes {
				if *out.Quotes[j].Total > *out.Quotes[i].Total {
					r++
				}
			}
			out.Quotes[i].Rank = &r
		}
	}
	return out, nil
}

// noteIfNotTopScored records in the audit trail that an award went to a quote
// other than the top-scored one. The award's justification is the reason (it is
// always required); this only makes the departure visible. Nothing is written
// while the scores are incomplete, the quotes sealed, or no weights are set.
func (p *Procurement) noteIfNotTopScored(ctx context.Context, tx pgx.Tx, st rfqState, winners []string, actor string) error {
	sc, err := p.computeScoring(ctx, tx, st, time.Now().UTC())
	if err != nil || sc.Weights == nil || !sc.Open {
		return err
	}
	top, won := false, false
	ranked := false
	for _, qs := range sc.Quotes {
		if qs.Rank == nil {
			return nil
		}
		ranked = true
		for _, w := range winners {
			if w == qs.QuoteID {
				won = true
				if *qs.Rank == 1 {
					top = true
				}
			}
		}
	}
	if !ranked || !won || top {
		return nil
	}
	return p.auditTx(ctx, tx, actor, "award.not_top_scored", st.id, "awarded to a quote that was not the top-scored one; see the award justification")
}
