package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
)

// The buying process (migration 082): the steps of IAG's ten-step process that
// no other record holds. Finance's cash check on a request, how suppliers were
// asked, who opened the offers, the committee's recommendation and its
// approval, and the closed file of a paid order.
//
// Recording a step never changes the record it is about. Two rules in Controls
// can make approval or award wait for a step; both are off by default.

// BuyingRules are the rules in force, as the screens show them.
type BuyingRules struct {
	RequireCashCheck     bool    `json:"requireCashCheck"`
	RequireAwardApproval bool    `json:"requireAwardApproval"`
	CEOInvoiceFrom       float64 `json:"ceoInvoiceFrom"`
	PettyCashLimit       float64 `json:"pettyCashLimit"`
	BaseCurrency         string  `json:"baseCurrency"`
}

// CashCheck is the latest cash check on a requisition.
type CashCheck struct {
	RequisitionID string  `json:"requisitionId"`
	Result        string  `json:"result"`
	Amount        float64 `json:"amount"`
	Currency      string  `json:"currency"`
	PayBy         string  `json:"payBy"`
	Note          string  `json:"note"`
	By            string  `json:"by"`
	At            string  `json:"at"`
}

// RfqOpening is who opened the offers together.
type RfqOpening struct {
	Members []string `json:"members"`
	Note    string   `json:"note"`
	Offers  int      `json:"offers"`
	By      string   `json:"by"`
	At      string   `json:"at"`
}

// AwardRecommendation is whom the committee recommends. Amounts is each
// recommended quote's total when it was recommended.
type AwardRecommendation struct {
	ID        string             `json:"id"`
	Amounts   map[string]float64 `json:"amounts"`
	BaseTotal float64            `json:"baseTotal"`
	Reason    string             `json:"reason"`
	Status    string             `json:"status"`
	By        string             `json:"by"`
	At        string             `json:"at"`
	DecidedBy string             `json:"decidedBy"`
	DecidedAt string             `json:"decidedAt"`
	Note      string             `json:"note"`
}

// RfqProcess is the committee's side of an RFQ.
type RfqProcess struct {
	RfqID          string               `json:"rfqId"`
	Method         string               `json:"method"`
	Opening        *RfqOpening          `json:"opening"`
	Recommendation *AwardRecommendation `json:"recommendation"`
}

// FileClosure is an order whose file is closed.
type FileClosure struct {
	PoID string `json:"poId"`
	Note string `json:"note"`
	By   string `json:"by"`
	At   string `json:"at"`
}

// BuyingProcess is everything recorded. An RFQ with nothing recorded, asked as
// a plain request for quotation, is left out.
type BuyingProcess struct {
	Rules      BuyingRules   `json:"rules"`
	CashChecks []CashCheck   `json:"cashChecks"`
	Rfqs       []RfqProcess  `json:"rfqs"`
	Closures   []FileClosure `json:"closures"`
}

func stamp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// eachRow runs a query and calls scan for every row.
func eachRow(ctx context.Context, q querier, scan func(pgx.Rows) error, sql string, args ...any) error {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// BuyingRules returns the rules in force.
func (p *Procurement) BuyingRules() BuyingRules {
	c := p.ctl()
	return BuyingRules{RequireCashCheck: c.RequireCashCheck, RequireAwardApproval: c.RequireAwardApproval,
		CEOInvoiceFrom: c.CEOInvoiceFrom, PettyCashLimit: c.PettyCashLimit, BaseCurrency: BaseCurrency()}
}

// GetBuyingProcess returns the rules and every step recorded.
func (p *Procurement) GetBuyingProcess(ctx context.Context) (*BuyingProcess, error) {
	out := &BuyingProcess{Rules: p.BuyingRules(), CashChecks: []CashCheck{}, Rfqs: []RfqProcess{}, Closures: []FileClosure{}}
	err := eachRow(ctx, p.pool, func(rows pgx.Rows) error {
		var c CashCheck
		var payBy, at *time.Time
		if err := rows.Scan(&c.RequisitionID, &c.Result, &c.Amount, &c.Currency, &payBy, &c.Note, &c.By, &at); err != nil {
			return err
		}
		c.PayBy, c.At = dayStr(payBy), stamp(at)
		out.CashChecks = append(out.CashChecks, c)
		return nil
	}, `SELECT DISTINCT ON (requisition_id) requisition_id::text, result, amount, currency, pay_by, note, checked_by, checked_at
		FROM requisition_cash_checks ORDER BY requisition_id, id DESC`)
	if err != nil {
		return nil, err
	}
	err = eachRow(ctx, p.pool, func(rows pgx.Rows) error {
		var r RfqProcess
		var o RfqOpening
		var rec AwardRecommendation
		var offers *int
		var recID *int64
		var base *float64
		var amounts []byte
		var oAt, recAt, decAt *time.Time
		if err := rows.Scan(&r.RfqID, &r.Method, &o.Members, &o.Note, &offers, &o.By, &oAt,
			&recID, &amounts, &base, &rec.Reason, &rec.Status, &rec.By, &recAt, &rec.DecidedBy, &decAt, &rec.Note); err != nil {
			return err
		}
		if offers != nil {
			o.Offers, o.At = *offers, stamp(oAt)
			r.Opening = &o
		}
		if recID != nil {
			if err := json.Unmarshal(amounts, &rec.Amounts); err != nil {
				return err
			}
			rec.ID, rec.BaseTotal, rec.At, rec.DecidedAt = fmt.Sprint(*recID), *base, stamp(recAt), stamp(decAt)
			r.Recommendation = &rec
		}
		out.Rfqs = append(out.Rfqs, r)
		return nil
	}, `SELECT q.id::text, q.method, o.members, COALESCE(o.note, ''), o.offers, COALESCE(o.recorded_by, ''), o.recorded_at,
		       r.id, r.amounts, r.base_total, COALESCE(r.reason, ''), COALESCE(r.status, ''), COALESCE(r.recommended_by, ''), r.recommended_at,
		       COALESCE(r.decided_by, ''), r.decided_at, COALESCE(r.decision_note, '')
		FROM rfqs q
		LEFT JOIN rfq_openings o ON o.rfq_id = q.id
		LEFT JOIN LATERAL (SELECT * FROM rfq_recommendations x WHERE x.rfq_id = q.id ORDER BY x.id DESC LIMIT 1) r ON TRUE
		WHERE q.method <> 'RFQ' OR o.rfq_id IS NOT NULL OR r.id IS NOT NULL
		ORDER BY q.created_at DESC, q.id`)
	if err != nil {
		return nil, err
	}
	err = eachRow(ctx, p.pool, func(rows pgx.Rows) error {
		var c FileClosure
		var at *time.Time
		if err := rows.Scan(&c.PoID, &c.Note, &c.By, &at); err != nil {
			return err
		}
		c.At = stamp(at)
		out.Closures = append(out.Closures, c)
		return nil
	}, `SELECT po_id::text, note, closed_by, closed_at FROM po_file_closures ORDER BY closed_at DESC`)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// inTx runs fn in a transaction and commits it when fn succeeds.
func (p *Procurement) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SaveCashCheck records Finance's word on a requisition still waiting for
// approval. It is kept with the amount checked, so a later increase asks for
// another check.
func (p *Procurement) SaveCashCheck(ctx context.Context, requisitionID, result string, payBy *time.Time, note, actor string) error {
	result, note = strings.ToLower(strings.TrimSpace(result)), strings.TrimSpace(note)
	if result != "confirmed" && result != "waiting" && result != "stopped" {
		return refuse(ErrInvalidArgument, "Choose whether the funds are confirmed, waiting for cash, or stopped.")
	}
	if result != "confirmed" && note == "" {
		return refuse(ErrInvalidArgument, "Give the reason, so the department knows.")
	}
	return p.inTx(ctx, func(tx pgx.Tx) error {
		var status, requester, currency string
		var total float64
		err := tx.QueryRow(ctx, `SELECT status, requester, total, currency FROM requisitions WHERE id::text = $1 FOR UPDATE`, requisitionID).
			Scan(&status, &requester, &total, &currency)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(status), "pending approval") {
			return refuse(ErrConflict, "This request is not waiting for approval, so its cash cannot be checked.")
		}
		if actorsOverlap(actor, requester) {
			return refuse(ErrForbidden, "Someone other than the requester must check the cash.")
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO requisition_cash_checks (requisition_id, result, amount, currency, pay_by, note, checked_by)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)`, requisitionID, result, total, currencyOrBase(currency), payBy, note, actor); err != nil {
			return err
		}
		return p.auditTx(ctx, tx, actor, "cash-check", requisitionID, "cash check: "+result)
	})
}

// assertCashChecked refuses approval while RequireCashCheck is on and Finance
// has not confirmed the cash for the amount now asked for.
func (p *Procurement) assertCashChecked(ctx context.Context, tx pgx.Tx, requisitionID string, total float64, currency string) error {
	if !p.ctl().RequireCashCheck || total <= 0 {
		return nil
	}
	var result, checkedCurrency string
	var amount float64
	err := tx.QueryRow(ctx, `SELECT result, amount, currency FROM requisition_cash_checks WHERE requisition_id::text = $1 ORDER BY id DESC LIMIT 1`, requisitionID).
		Scan(&result, &amount, &checkedCurrency)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return refuse(ErrConflict, "Finance has not checked the cash for this request yet.")
	case err != nil:
		return err
	case result != "confirmed":
		return refuse(ErrConflict, "Finance has not confirmed the cash for this request.")
	case total-amount > approvalEpsilon || !strings.EqualFold(checkedCurrency, currencyOrBase(currency)):
		return refuse(ErrConflict, "The amount has changed since Finance checked the cash. Ask Finance to check it again.")
	}
	return nil
}

var rfqMethods = []string{"RFQ", "RFP", "Tender"}

func rfqOver(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "awarded", "cancelled", "canceled":
		return true
	}
	return false
}

// SetRfqMethod records how suppliers are asked. It is fixed once one has answered.
func (p *Procurement) SetRfqMethod(ctx context.Context, rfqID, method, actor string) error {
	if !slices.Contains(rfqMethods, method) {
		return refuse(ErrInvalidArgument, "Choose RFQ, RFP or Tender.")
	}
	return p.inTx(ctx, func(tx pgx.Tx) error {
		st, err := loadRfqState(ctx, tx, rfqID, true)
		if err != nil {
			return err
		}
		if rfqOver(st.status) {
			return refuse(ErrConflict, "This request for quotation is already "+strings.ToLower(st.status)+".")
		}
		if quoted, err := rfqHasQuotes(ctx, tx, st.id); err != nil {
			return err
		} else if quoted {
			return refuse(ErrConflict, "Suppliers have already answered, so this cannot change.")
		}
		if _, err := tx.Exec(ctx, `UPDATE rfqs SET method = $2 WHERE id::text = $1`, st.id, method); err != nil {
			return err
		}
		return p.auditTx(ctx, tx, actor, "update", st.id, "asked as "+method)
	})
}

// openedRfq locks an RFQ whose offers may be looked at: not awarded, no longer
// taking quotes, and no longer sealed.
func openedRfq(ctx context.Context, tx pgx.Tx, rfqID string) (rfqState, error) {
	st, err := loadRfqState(ctx, tx, rfqID, true)
	if err != nil {
		return st, err
	}
	if rfqOver(st.status) {
		return st, refuse(ErrConflict, "This request for quotation is already "+strings.ToLower(st.status)+".")
	}
	now := docNow().UTC()
	if st.sealedAt(now) || (st.due != nil && st.assertQuotable(now) == nil) {
		return st, refuse(ErrConflict, "The offers are not open yet. Suppliers can still answer.")
	}
	return st, nil
}

// RecordRfqOpening records who opened the offers together. It is written once.
func (p *Procurement) RecordRfqOpening(ctx context.Context, rfqID string, members []string, note, actor string) error {
	var present []string
	seen := map[string]bool{}
	for _, m := range members {
		m = strings.Join(strings.Fields(m), " ")
		if k := strings.ToLower(m); k != "" && !seen[k] {
			seen[k] = true
			present = append(present, m)
		}
	}
	if len(present) < 2 {
		return refuse(ErrInvalidArgument, "At least two different people open the offers together.")
	}
	return p.inTx(ctx, func(tx pgx.Tx) error {
		st, err := openedRfq(ctx, tx, rfqID)
		if err != nil {
			return err
		}
		var offers int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM rfq_quotes WHERE rfq_id::text = $1`, st.id).Scan(&offers); err != nil {
			return err
		}
		if offers == 0 {
			return refuse(ErrConflict, "There are no offers to open.")
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO rfq_openings (rfq_id, members, note, offers, recorded_by) VALUES ($1::uuid, $2, $3, $4, $5)
			ON CONFLICT (rfq_id) DO NOTHING`, st.id, present, strings.TrimSpace(note), offers, actor)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse(ErrConflict, "The opening of these offers is already recorded.")
		}
		return p.auditTx(ctx, tx, actor, "opening", st.id, fmt.Sprintf("%d offers opened by %s", offers, strings.Join(present, ", ")))
	})
}

type recommendation struct {
	id      int64
	amounts map[string]float64
	base    float64
	status  string
	by      string
}

// latestRecommendation returns the recommendation that counts, or nil.
func latestRecommendation(ctx context.Context, tx pgx.Tx, rfqID string) (*recommendation, error) {
	var r recommendation
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT id, amounts, base_total, status, recommended_by FROM rfq_recommendations WHERE rfq_id::text = $1 ORDER BY id DESC LIMIT 1`, rfqID).
		Scan(&r.id, &raw, &r.base, &r.status, &r.by)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, json.Unmarshal(raw, &r.amounts)
}

// RecommendAward sends the committee's choice for approval. It replaces one
// still waiting or rejected, never one already approved.
func (p *Procurement) RecommendAward(ctx context.Context, rfqID string, quoteIDs []string, reason, actor string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return refuse(ErrInvalidArgument, "Give the committee's reasons.")
	}
	return p.inTx(ctx, func(tx pgx.Tx) error {
		st, err := openedRfq(ctx, tx, rfqID)
		if err != nil {
			return err
		}
		if last, err := latestRecommendation(ctx, tx, st.id); err != nil {
			return err
		} else if last != nil && last.status == "approved" {
			return refuse(ErrConflict, "The recommended award is already approved.")
		}
		quotes, err := loadQuotes(ctx, tx, st.id, "")
		if err != nil {
			return err
		}
		amounts, base := map[string]float64{}, decimal.Zero
		for _, id := range quoteIDs {
			id = strings.TrimSpace(id)
			if _, twice := amounts[id]; id == "" || twice {
				continue
			}
			i := slices.IndexFunc(quotes, func(q models.RfqQuote) bool { return q.ID == id })
			if i < 0 || quotes[i].Amount == nil {
				return refuse(ErrInvalidArgument, "That offer is not on this request for quotation.")
			}
			if err := assertSupplierUsable(ctx, tx, quotes[i].VendorID, useAward); err != nil {
				return err
			}
			currency := currencyOrBase(quotes[i].Currency)
			b, err := p.baseOf(ctx, tx, money(*quotes[i].Amount), currency)
			if errors.Is(err, ErrNoFXRate) {
				return refuse(ErrConflict, "There is no exchange rate for "+currency+". Add it, then recommend again.")
			}
			if err != nil {
				return err
			}
			amounts[id], base = *quotes[i].Amount, base.Add(b)
		}
		if len(amounts) == 0 {
			return refuse(ErrInvalidArgument, "Choose the offer you recommend.")
		}
		raw, err := json.Marshal(amounts)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO rfq_recommendations (rfq_id, amounts, base_total, reason, recommended_by) VALUES ($1::uuid, $2, $3, $4, $5)`,
			st.id, raw, base, reason, actor); err != nil {
			return err
		}
		return p.auditTx(ctx, tx, actor, "recommend", st.id, "award recommended: "+reason)
	})
}

// DecideAward approves or rejects the recommendation waiting. The person who
// recommended may not decide, and the decider must hold the order approval
// permission for the highest band the amount reaches.
func (p *Procurement) DecideAward(ctx context.Context, rfqID string, approve bool, note, actor string, hasPerm func(string) bool) error {
	note = strings.TrimSpace(note)
	if !approve && note == "" {
		return refuse(ErrInvalidArgument, "Give the reason, so the committee can look again.")
	}
	return p.inTx(ctx, func(tx pgx.Tx) error {
		st, err := loadRfqState(ctx, tx, rfqID, true)
		if err != nil {
			return err
		}
		if rfqOver(st.status) {
			return refuse(ErrConflict, "This request for quotation is already "+strings.ToLower(st.status)+".")
		}
		rec, err := latestRecommendation(ctx, tx, st.id)
		if err != nil {
			return err
		}
		if rec == nil || rec.status != "pending" {
			return refuse(ErrConflict, "There is no recommended award waiting for a decision.")
		}
		if actorsOverlap(actor, rec.by) {
			return refuse(ErrForbidden, "Someone other than the person who recommended the award must decide it.")
		}
		tiers, err := p.poApprovalTiers(ctx, tx)
		if err != nil {
			return err
		}
		if need := requiredTiers(tiers, rec.base); len(need) > 0 && !hasPerm(need[len(need)-1].RequiredPerm) {
			return refuse(ErrForbidden, "An award of this amount must be decided by: "+need[len(need)-1].Label+".")
		}
		status, action := "approved", "approve"
		if !approve {
			status, action = "rejected", "reject"
		}
		if _, err := tx.Exec(ctx, `
			UPDATE rfq_recommendations SET status = $2, decided_by = $3, decided_at = NOW(), decision_note = $4 WHERE id = $1`,
			rec.id, status, actor, note); err != nil {
			return err
		}
		return p.auditTx(ctx, tx, actor, action, st.id, "recommended award "+status)
	})
}

// assertAwardApproved refuses an award while RequireAwardApproval is on and it
// is not the approved recommendation, at no more than the amounts approved.
func (p *Procurement) assertAwardApproved(ctx context.Context, tx pgx.Tx, rfqID string, awarded map[string]float64) error {
	if !p.ctl().RequireAwardApproval {
		return nil
	}
	rec, err := latestRecommendation(ctx, tx, rfqID)
	if err != nil {
		return err
	}
	if rec == nil || rec.status != "approved" {
		return refuse(ErrConflict, "This award needs an approved recommendation first.")
	}
	for id, total := range awarded {
		approved, ok := rec.amounts[id]
		if !ok {
			return refuse(ErrConflict, "This offer is not the one that was approved.")
		}
		if total-approved > approvalEpsilon {
			return refuse(ErrConflict, "The offer is now higher than the amount that was approved. Recommend it again.")
		}
	}
	return nil
}

// CloseOrderFile closes the file of an order whose every invoice is paid.
func (p *Procurement) CloseOrderFile(ctx context.Context, poID string, statementAgrees bool, note, actor string) error {
	if !statementAgrees {
		return refuse(ErrInvalidArgument, "Check the supplier's statement first. The file closes when it agrees.")
	}
	return p.inTx(ctx, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `SELECT id::text FROM purchase_orders WHERE id::text = $1 FOR UPDATE`, poID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var live, paid int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(*) FILTER (WHERE lower(trim(status)) = 'paid') FROM invoices
			WHERE po_id::text = $1 AND lower(trim(status)) NOT IN ('rejected', 'cancelled', 'canceled', 'void')`, id).Scan(&live, &paid); err != nil {
			return err
		}
		if live == 0 || paid < live {
			return refuse(ErrConflict, "The file closes once every invoice on the order is paid.")
		}
		tag, err := tx.Exec(ctx, `INSERT INTO po_file_closures (po_id, note, closed_by) VALUES ($1::uuid, $2, $3) ON CONFLICT (po_id) DO NOTHING`,
			id, strings.TrimSpace(note), actor)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse(ErrConflict, "This file is already closed.")
		}
		return p.auditTx(ctx, tx, actor, "close-file", id, "order file closed")
	})
}
