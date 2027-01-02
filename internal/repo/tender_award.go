package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
)

// Tender awards (plan 3.3): the minimum number of quotes, and awards split
// between suppliers line by line.

// minReasonLen is the shortest award justification accepted as the written
// reason for awarding on fewer quotes than the rule asks for.
const minReasonLen = 10

// QuorumInfo says how many quotes an RFQ has against what the rule asks for.
// Only a supplier that sent a quote with a price on at least one line counts;
// one that declined (sent nothing, or only no-bids) is listed in NotQuoted but
// does not.
type QuorumInfo struct {
	Counted int `json:"counted"`
	// MinQuotes applies to an award of FromAmount (base currency) or more.
	MinQuotes  int      `json:"minQuotes"`
	FromAmount float64  `json:"fromAmount"`
	Enforced   bool     `json:"enforced"`
	NotQuoted  []string `json:"notQuoted"`
}

const countedQuotesSQL = `
	SELECT COUNT(DISTINCT q.vendor_id) FROM rfq_quotes q
	WHERE q.rfq_id::text = $1 AND (
	    NOT EXISTS (SELECT 1 FROM rfq_quote_lines l WHERE l.quote_id = q.id)
	    OR EXISTS (SELECT 1 FROM rfq_quote_lines l WHERE l.quote_id = q.id AND NOT l.no_bid AND l.qty > 0))`

func (p *Procurement) quorumInfo(ctx context.Context, q querier, rfqID string) (QuorumInfo, error) {
	c := p.ctl()
	info := QuorumInfo{MinQuotes: c.MinQuotes, FromAmount: c.MinQuotesFrom, Enforced: c.EnforceMinQuotes, NotQuoted: []string{}}
	if err := q.QueryRow(ctx, countedQuotesSQL, rfqID).Scan(&info.Counted); err != nil {
		return info, err
	}
	rows, err := q.Query(ctx, `
		SELECT v::text FROM rfqs r, unnest(r.invited_vendor_ids) AS v
		WHERE r.id::text = $1 AND NOT EXISTS (
		    SELECT 1 FROM rfq_quotes q WHERE q.rfq_id = r.id AND q.vendor_id = v AND (
		        NOT EXISTS (SELECT 1 FROM rfq_quote_lines l WHERE l.quote_id = q.id)
		        OR EXISTS (SELECT 1 FROM rfq_quote_lines l WHERE l.quote_id = q.id AND NOT l.no_bid AND l.qty > 0)))`, rfqID)
	if err != nil {
		return info, err
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return info, err
		}
		info.NotQuoted = append(info.NotQuoted, v)
	}
	return info, rows.Err()
}

// checkQuorum applies the minimum-quotes rule to an award worth baseTotal in
// base currency. An award on fewer quotes needs its justification to be the
// reason (at least minReasonLen characters): then it goes ahead and the audit
// trail says so. With the rule not enforced it only warns. It returns the
// number of quotes counted and the number the rule asked for (0 when the
// award is below the threshold).
func (p *Procurement) checkQuorum(ctx context.Context, tx pgx.Tx, rfqID string, baseTotal decimal.Decimal, rated bool, justification, actor string) (warnings []string, counted, required int, err error) {
	c := p.ctl()
	if err = tx.QueryRow(ctx, countedQuotesSQL, rfqID).Scan(&counted); err != nil {
		return nil, 0, 0, err
	}
	if c.MinQuotes <= 0 || (rated && baseTotal.LessThan(decimal.NewFromFloat(c.MinQuotesFrom))) {
		return nil, counted, 0, nil
	}
	if !rated {
		return []string{"The minimum number of quotes could not be checked: no exchange rate is on file for the award's currency."}, counted, 0, nil
	}
	required = c.MinQuotes
	if counted >= required {
		return nil, counted, required, nil
	}
	msg := fmt.Sprintf("Only %d of the %d quotes needed for an award of %s %s or more came in.", counted, required, BaseCurrency(), fmt2(decimal.NewFromFloat(c.MinQuotesFrom)))
	if c.EnforceMinQuotes && len([]rune(strings.TrimSpace(justification))) < minReasonLen {
		return nil, counted, required, refuse(ErrConflict, msg+" Give the reason for awarding on fewer in the award justification.")
	}
	if err = p.auditTx(ctx, tx, actor, "award.few_quotes", rfqID, fmt.Sprintf("%s Reason: %s", msg, strings.TrimSpace(justification))); err != nil {
		return nil, counted, required, err
	}
	return []string{msg}, counted, required, nil
}

// recordAward notes one order an award raised, and how the RFQ was awarded.
func recordAward(ctx context.Context, tx pgx.Tx, rfqID, kind, quoteID, vendorID, poID string, lineIDs []string, counted, required int, actor string) error {
	if lineIDs == nil {
		lineIDs = []string{}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO rfq_awards (rfq_id, quote_id, vendor_id, po_id, rfq_line_ids, created_by)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3::uuid, $4::uuid, $5::uuid[], $6)`,
		rfqID, quoteID, vendorID, poID, lineIDs, auditOr(actor)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE rfqs SET award_kind = $2, quotes_counted = $3, min_quotes = NULLIF($4, 0) WHERE id::text = $1`, rfqID, kind, counted, required)
	return err
}

// SplitAssignment names the winner of one RFQ line: a quote, or a supplier
// (whose latest quote is meant).
type SplitAssignment struct {
	RfqLineID string
	QuoteID   string
	VendorID  string
}

// SplitAwardInput is an award with a winner per line.
type SplitAwardInput struct {
	Justification string
	BudgetID      string
	ExpectedDate  *time.Time
	Assignments   []SplitAssignment
	Terms         POPaymentTerms
}

// SplitAwardResult is the orders a split award raised, one per supplier.
type SplitAwardResult struct {
	Orders   []*models.Po `json:"orders"`
	Warnings []string     `json:"warnings"`
}

type splitGroup struct {
	quote   models.RfqQuote
	lineIDs []string
	lines   []models.PoLine
	total   float64
	poID    string
}

// tenderLine is an RFQ line as an award reads it.
type tenderLine struct {
	id, item, desc, uom string
	no                  int
	service             bool
}

func loadTenderLines(ctx context.Context, tx pgx.Tx, rfqID string) ([]tenderLine, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text, COALESCE(item_id::text, ''), description, uom, line_no, service
		FROM rfq_lines WHERE rfq_id::text = $1 ORDER BY line_no, id`, rfqID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (l tenderLine, err error) {
		err = r.Scan(&l.id, &l.item, &l.desc, &l.uom, &l.no, &l.service)
		return
	})
}

// poLine is the order line a winning offer on this line buys. Goods need a
// catalogue item; a service is ordered by its description.
func (l tenderLine) poLine(qty, price float64) (models.PoLine, error) {
	if l.item != "" {
		return models.PoLine{ItemID: l.item, Qty: qty, Price: price}, nil
	}
	if !l.service {
		return models.PoLine{}, fmt.Errorf("%w: RFQ line %d has no catalogue item; link one before awarding, or mark it as a service", ErrInvalidArgument, l.no)
	}
	return models.PoLine{Description: l.desc, UOM: l.uom, Qty: qty, Price: price}, nil
}

func vendorLabel(ctx context.Context, q querier, id string) string {
	var name string
	if err := q.QueryRow(ctx, `SELECT name FROM vendors WHERE id::text = $1`, id).Scan(&name); err != nil || name == "" {
		return "that supplier"
	}
	return name
}

// AwardRfqSplit awards each RFQ line to the supplier chosen for it: one order
// per supplier, from that supplier's own quote (its quantity and price), all
// in one transaction. The requisition's reserve is released once, by the first
// order, as for a single award; cancelling every order gives every commitment
// back. The tender's rules apply to the award as a whole: a sealed RFQ cannot
// be awarded, the minimum number of quotes, and the requisition's ceiling on
// the sum of its orders.
func (p *Procurement) AwardRfqSplit(ctx context.Context, rfqID string, in SplitAwardInput, actor string) (*SplitAwardResult, error) {
	rfqID = strings.TrimSpace(rfqID)
	justification := strings.TrimSpace(in.Justification)
	if rfqID == "" {
		return nil, fmt.Errorf("%w: rfqId is required", ErrInvalidArgument)
	}
	if justification == "" {
		return nil, fmt.Errorf("%w: justification is required to award", ErrInvalidArgument)
	}
	if len(in.Assignments) == 0 {
		return nil, fmt.Errorf("%w: choose a winner for at least one line", ErrInvalidArgument)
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
	if s := strings.ToLower(strings.TrimSpace(st.status)); s == "awarded" || s == "cancelled" {
		return nil, fmt.Errorf("%w: RFQ %s is already %s", ErrInvalidArgument, rfqID, st.status)
	}
	now := docNow().UTC()
	if st.sealedAt(now) {
		return nil, fmt.Errorf("%w: RFQ is sealed until %s; it can be awarded after evaluation", ErrConflict, deref(st.sealedUntil(now)))
	}
	if st.requisitionID != nil {
		if err := assertRequisitionOrderable(ctx, tx, *st.requisitionID); err != nil {
			return nil, err
		}
	}

	quotes, err := loadQuotes(ctx, tx, st.id, "")
	if err != nil {
		return nil, err
	}
	rfqLines, err := loadTenderLines(ctx, tx, st.id)
	if err != nil {
		return nil, err
	}
	byLine := map[string]tenderLine{}
	for _, l := range rfqLines {
		byLine[l.id] = l
	}
	if len(rfqLines) == 0 {
		return nil, fmt.Errorf("%w: this RFQ has no lines to split; award a single winner", ErrInvalidArgument)
	}

	// Every line with an offer needs a winner, and each has only one.
	assigned := map[string]bool{}
	var groups []*splitGroup
	byQuote := map[string]*splitGroup{}
	for _, a := range in.Assignments {
		lineID := strings.TrimSpace(a.RfqLineID)
		l, ok := byLine[lineID]
		if !ok {
			return nil, fmt.Errorf("%w: that RFQ line is not on this RFQ", ErrInvalidArgument)
		}
		if assigned[lineID] {
			return nil, fmt.Errorf("%w: RFQ line %d has more than one winner", ErrInvalidArgument, l.no)
		}
		assigned[lineID] = true
		var win *models.RfqQuote
		for i := range quotes { // newest first
			if (strings.TrimSpace(a.QuoteID) != "" && quotes[i].ID == strings.TrimSpace(a.QuoteID)) ||
				(strings.TrimSpace(a.QuoteID) == "" && strings.TrimSpace(a.VendorID) != "" && quotes[i].VendorID == strings.TrimSpace(a.VendorID)) {
				win = &quotes[i]
				break
			}
		}
		if win == nil {
			return nil, fmt.Errorf("%w: no matching quote for RFQ line %d", ErrNotFound, l.no)
		}
		var offer *models.RfqQuoteLine
		for i := range win.Lines {
			if win.Lines[i].RfqLineID == lineID && !win.Lines[i].NoBid && win.Lines[i].Qty > 0 && win.Lines[i].UnitPrice != nil {
				offer = &win.Lines[i]
			}
		}
		if offer == nil {
			return nil, fmt.Errorf("%w: %s did not price RFQ line %d", ErrInvalidArgument, vendorLabel(ctx, tx, win.VendorID), l.no)
		}
		ln, err := l.poLine(offer.Qty, *offer.UnitPrice)
		if err != nil {
			return nil, err
		}
		g := byQuote[win.ID]
		if g == nil {
			g = &splitGroup{quote: *win}
			byQuote[win.ID] = g
			groups = append(groups, g)
		}
		g.lineIDs = append(g.lineIDs, lineID)
		g.lines = append(g.lines, ln)
		g.total += offer.Qty * *offer.UnitPrice
	}
	for _, l := range rfqLines {
		if assigned[l.id] {
			continue
		}
		for _, q := range quotes {
			for _, ql := range q.Lines {
				if ql.RfqLineID == l.id && !ql.NoBid && ql.Qty > 0 {
					return nil, fmt.Errorf("%w: RFQ line %d has offers but no winner", ErrInvalidArgument, l.no)
				}
			}
		}
	}

	totals := map[string]float64{}
	for _, g := range groups {
		totals[g.quote.ID] = g.total
	}
	if err := p.assertAwardApproved(ctx, tx, st.id, totals); err != nil {
		return nil, err
	}

	// The minimum quotes, on the whole award.
	allBase, rated := decimal.Zero, true
	for _, g := range groups {
		b, err := p.baseOf(ctx, tx, money(g.total), currencyOrBase(g.quote.Currency))
		if errors.Is(err, ErrNoFXRate) {
			rated = false
			break
		}
		if err != nil {
			return nil, err
		}
		allBase = allBase.Add(b)
	}
	warnings, counted, required, err := p.checkQuorum(ctx, tx, st.id, allBase, rated, justification, actor)
	if err != nil {
		return nil, err
	}

	for _, g := range groups {
		if err := assertSupplierUsable(ctx, tx, g.quote.VendorID, useAward); err != nil {
			return nil, err
		}
	}
	reqID := deref(st.requisitionID)
	if err := lockRequisition(ctx, tx, reqID); err != nil {
		return nil, err
	}
	budgetID := strings.TrimSpace(in.BudgetID)
	if budgetID == "" && reqID != "" {
		var reqBudget *string
		if err := tx.QueryRow(ctx, `SELECT budget_id::text FROM requisitions WHERE id::text = $1`, reqID).Scan(&reqBudget); err != nil && err != pgx.ErrNoRows {
			return nil, err
		} else if reqBudget != nil {
			budgetID = strings.TrimSpace(*reqBudget)
		}
	}

	createdDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	title := strings.TrimSpace(st.title)
	if title == "" {
		title = "Awarded from " + rfqID
	}
	for _, g := range groups {
		cur := currencyOrBase(g.quote.Currency)
		status, err := p.poInitialStatus(ctx, tx, g.total, cur)
		if err != nil {
			return nil, err
		}
		if _, err := insertWithDocNo(ctx, tx, docKindPurchaseOrder, now, purchaseOrdersDocNoKey, func(q pgx.Tx, docNo string) error {
			return q.QueryRow(ctx, `
				INSERT INTO purchase_orders (doc_no, vendor_id, title, total, currency, status, created_at, expected_date, budget_id, requisition_id, created_by)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,'')::uuid,NULLIF($10,'')::uuid,$11) RETURNING id::text`,
				docNo, g.quote.VendorID, title, g.total, cur, status, createdDay, in.ExpectedDate, budgetID, reqID, actor,
			).Scan(&g.poID)
		}); err != nil {
			return nil, err
		}
		for _, l := range g.lines {
			if err := insertPOLine(ctx, tx, g.poID, l); err != nil {
				return nil, err
			}
		}
		if err := applyPOPaymentTerms(ctx, tx, g.poID, in.Terms); err != nil {
			return nil, err
		}
		if err := fillDefaultDelivery(ctx, tx, g.poID); err != nil {
			return nil, err
		}
		w, err := p.awardContractRules(ctx, tx, g.poID, g.quote.VendorID, cur, g.total, g.lines, createdDay, actor)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, w...)
		if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = open_pos + 1 WHERE id::text = $1`, g.quote.VendorID); err != nil {
			return nil, err
		}
		if err := recordAward(ctx, tx, st.id, "split", g.quote.ID, g.quote.VendorID, g.poID, g.lineIDs, counted, required, actor); err != nil {
			return nil, err
		}
		// Each order books its own commitment; the first also converts the
		// requisition's reserve, and the flag on the requisition keeps the
		// rest from releasing it again.
		if err := p.applyPOEncumbrance(ctx, tx, g.poID, budgetID, reqID, money(g.total)); err != nil {
			return nil, err
		}
		if status == "Approved" {
			if err := p.queueOrderApproved(ctx, tx, g.poID, actor); err != nil {
				return nil, err
			}
		}
	}
	over, err := p.checkRequisitionOverage(ctx, tx, reqID, actor)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, over...)

	winners := make([]string, 0, len(groups))
	for _, g := range groups {
		winners = append(winners, g.quote.ID)
	}
	if err := p.noteIfNotTopScored(ctx, tx, st, winners, actor); err != nil {
		return nil, err
	}

	// The tender's winner on record is the supplier with the most value.
	lead := groups[0]
	for _, g := range groups[1:] {
		if g.total > lead.total {
			lead = g
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE rfqs SET winner_vendor_id = $2::uuid, status = 'Awarded', awarded_at = $3, award_justification = $4, awarded_quote_id = $5::uuid
		WHERE id::text = $1`, st.id, lead.quote.VendorID, now, justification, lead.quote.ID); err != nil {
		return nil, err
	}
	won := make([]string, 0, len(groups))
	for _, g := range groups {
		won = append(won, g.quote.VendorID)
	}
	if err := p.queueTenderDecided(ctx, tx, st.id, won, actor); err != nil {
		return nil, err
	}
	if reqID != "" {
		if _, err := tx.Exec(ctx, `UPDATE requisitions SET status = 'Ordered' WHERE id::text = $1`, reqID); err != nil {
			return nil, err
		}
	}
	var parts []string
	for _, g := range groups {
		parts = append(parts, fmt.Sprintf("%s: %d line(s), %.2f %s (po=%s)", g.quote.VendorID, len(g.lines), g.total, g.quote.Currency, g.poID))
	}
	if err := p.auditTx(ctx, tx, actor, "award", st.id, fmt.Sprintf("split award to %d supplier(s): %s; justification: %s", len(groups), strings.Join(parts, "; "), justification)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	out := &SplitAwardResult{Orders: []*models.Po{}, Warnings: warnings}
	if out.Warnings == nil {
		out.Warnings = []string{}
	}
	for _, g := range groups {
		po, err := p.GetPurchaseOrder(ctx, g.poID)
		if err != nil {
			return nil, err
		}
		out.Orders = append(out.Orders, po)
	}
	return out, nil
}
