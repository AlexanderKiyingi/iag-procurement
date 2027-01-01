package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/events"
)

// Landed costs (migration 081): what it cost to bring goods in, on top of the
// supplier's price. A document covers one or more posted goods receipts; its
// charges are shared over their stock lines and, once posted, the warehouse
// adds each share to the value of the goods.

const landedCostsDocNoKey = "landed_costs_doc_no_key"

// Landed cost statuses and ways to share the cost.
const (
	LandedCostDraft     = "Draft"
	LandedCostPosted    = "Posted"
	LandedCostCancelled = "Cancelled"

	LandedByValue    = "value"
	LandedByQuantity = "quantity"
)

// LandedCostChargeInput is one thing paid for. FXRate is what one unit of
// Currency is worth; 0 takes the rate on file.
type LandedCostChargeInput struct {
	Description string  `json:"description"`
	VendorID    string  `json:"vendorId"`
	Reference   string  `json:"reference"`
	Currency    string  `json:"currency"`
	Amount      float64 `json:"amount"`
	FXRate      float64 `json:"fxRate"`
}

// LandedCostInput is a whole document: saving a draft replaces all of it.
type LandedCostInput struct {
	GrnIDs  []string                `json:"grnIds"`
	Basis   string                  `json:"basis"`
	Notes   string                  `json:"notes"`
	Charges []LandedCostChargeInput `json:"charges"`
}

// LandedCostCharge is a stored charge.
type LandedCostCharge struct {
	Description string  `json:"description"`
	VendorID    string  `json:"vendorId"`
	VendorName  string  `json:"vendorName"`
	Reference   string  `json:"reference"`
	Currency    string  `json:"currency"`
	Amount      float64 `json:"amount"`
	FXRate      float64 `json:"fxRate"`
	BaseAmount  float64 `json:"baseAmount"`
}

// LandedCostReceipt is a receipt the cost is for. Outcome is the warehouse's
// word on it: "" until it answers, then applied, not_applied, reversed or
// cancelled.
type LandedCostReceipt struct {
	GrnID           string  `json:"grnId"`
	GrnNo           string  `json:"grnNo"`
	PoNo            string  `json:"poNo"`
	VendorName      string  `json:"vendorName"`
	Date            string  `json:"date"`
	Outcome         string  `json:"outcome"`
	OutcomeNote     string  `json:"outcomeNote"`
	StockAmount     float64 `json:"stockAmount"`
	UsedAmount      float64 `json:"usedAmount"`
	UnappliedAmount float64 `json:"unappliedAmount"`
}

// LandedCostShare is one received line's part of the cost.
type LandedCostShare struct {
	GrnID   string  `json:"grnId"`
	GrnNo   string  `json:"grnNo"`
	SKU     string  `json:"sku"`
	Item    string  `json:"item"`
	Unit    string  `json:"unit"`
	Qty     float64 `json:"qty"`
	Value   float64 `json:"value"`
	Amount  float64 `json:"amount"`
	PerUnit float64 `json:"perUnit"`
}

// LandedCost is a document. Currency is the base currency: Total, Value and
// every share are in it.
type LandedCost struct {
	ID           string              `json:"id"`
	DocNo        string              `json:"docNo"`
	Status       string              `json:"status"`
	Basis        string              `json:"basis"`
	Currency     string              `json:"currency"`
	Total        float64             `json:"total"`
	Notes        string              `json:"notes"`
	CreatedBy    string              `json:"createdBy"`
	CreatedAt    string              `json:"createdAt"`
	PostedBy     string              `json:"postedBy,omitempty"`
	PostedAt     string              `json:"postedAt,omitempty"`
	CancelledBy  string              `json:"cancelledBy,omitempty"`
	CancelledAt  string              `json:"cancelledAt,omitempty"`
	CancelReason string              `json:"cancelReason,omitempty"`
	Receipts     []LandedCostReceipt `json:"receipts"`
	Charges      []LandedCostCharge  `json:"charges,omitempty"`
	Shares       []LandedCostShare   `json:"shares,omitempty"`
}

// shareOut divides total in proportion to weights, to the cent, with the cents
// that do not divide going to the largest, so the parts always add up.
func shareOut(total decimal.Decimal, weights []decimal.Decimal) []decimal.Decimal {
	sum, largest := decimal.Zero, 0
	for i, w := range weights {
		sum = sum.Add(w)
		if w.GreaterThan(weights[largest]) {
			largest = i
		}
	}
	out := make([]decimal.Decimal, len(weights))
	if !sum.IsPositive() {
		return out
	}
	left := total
	for i, w := range weights {
		out[i] = total.Mul(w).Div(sum).Truncate(2)
		left = left.Sub(out[i])
	}
	out[largest] = out[largest].Add(left)
	return out
}

// landedLine is a received stock line a cost can land on, less what was since
// sent back to the supplier.
type landedLine struct {
	id              int
	grnID, sku, uom string
	qty, value      decimal.Decimal
}

// landedLines reads the receipts' stock lines, valued in the base currency. The
// receipts are locked, so nothing is returned from them meanwhile.
func (p *Procurement) landedLines(ctx context.Context, tx pgx.Tx, grnIDs []string) ([]landedLine, error) {
	type receipt struct {
		id, no, status, currency string
		rate                     *decimal.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT g.id::text, COALESCE(g.doc_no, ''), g.status, COALESCE(po.currency, ''),
		       CASE WHEN po.fx_rate_stamped_at IS NOT NULL AND po.fx_rate_to_base > 0 THEN po.fx_rate_to_base END
		FROM grns g LEFT JOIN purchase_orders po ON po.id = g.po_id
		WHERE g.id::text = ANY($1) ORDER BY g.id FOR UPDATE OF g`, grnIDs)
	if err != nil {
		return nil, err
	}
	receipts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x receipt, err error) {
		err = r.Scan(&x.id, &x.no, &x.status, &x.currency, &x.rate)
		return
	})
	if err != nil {
		return nil, err
	}
	if len(receipts) != len(grnIDs) {
		return nil, fmt.Errorf("%w: a goods receipt could not be found", ErrInvalidArgument)
	}
	var out []landedLine
	for _, g := range receipts {
		if !grnPosted(g.status) {
			return nil, fmt.Errorf("%w: receipt %s is not posted, so there is nothing to add a cost to", ErrConflict, orID(g.no, g.id))
		}
		rate, err := p.orderRate(ctx, tx, g.currency, g.rate)
		if err != nil {
			return nil, err
		}
		if !rate.IsPositive() {
			return nil, fmt.Errorf("%w: receipt %s is in %s. Add its exchange rate first", ErrNoFXRate, orID(g.no, g.id), g.currency)
		}
		rows, err := tx.Query(ctx, `
			SELECT x.id, x.sku, x.uom, x.qty, x.qty * x.unit_price FROM (
				SELECT gl.id, i.sku, i.uom, gl.unit_price,
				       gl.qty - COALESCE((SELECT SUM(rl.qty) FROM supplier_return_lines rl JOIN supplier_returns r ON r.id = rl.return_id
				                          WHERE rl.grn_line_id = gl.id AND r.sent_at IS NOT NULL AND r.status <> 'Cancelled'), 0) AS qty
				FROM grn_lines gl JOIN items i ON i.id = gl.item_id
				WHERE gl.grn_id::text = $1 AND i.stockable) x
			WHERE x.qty > 0 ORDER BY x.id`, g.id)
		if err != nil {
			return nil, err
		}
		lines, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (l landedLine, err error) {
			err = r.Scan(&l.id, &l.sku, &l.uom, &l.qty, &l.value)
			l.grnID, l.value = g.id, l.value.Mul(rate)
			return
		})
		if err != nil {
			return nil, err
		}
		if len(lines) == 0 {
			return nil, fmt.Errorf("%w: receipt %s has no stock items left to add a cost to", ErrInvalidArgument, orID(g.no, g.id))
		}
		out = append(out, lines...)
	}
	return out, nil
}

// orderRate is the rate an order's prices are turned into the base currency at:
// the one frozen on the order, else today's. Zero when there is none.
func (p *Procurement) orderRate(ctx context.Context, tx pgx.Tx, currency string, stamped *decimal.Decimal) (decimal.Decimal, error) {
	if currencyOrBase(currency) == BaseCurrency() {
		return decimal.NewFromInt(1), nil
	}
	if stamped != nil && stamped.IsPositive() {
		return *stamped, nil
	}
	rate, _, err := p.lookupFXRateToBase(ctx, tx, currency)
	return rate, err
}

// writeLandedCost replaces a draft's receipts, charges and shares.
func (p *Procurement) writeLandedCost(ctx context.Context, tx pgx.Tx, id string, in LandedCostInput) error {
	basis := strings.ToLower(strings.TrimSpace(in.Basis))
	if basis == "" {
		basis = LandedByValue
	}
	if basis != LandedByValue && basis != LandedByQuantity {
		return fmt.Errorf("%w: share the cost by value or by quantity", ErrInvalidArgument)
	}
	var grnIDs []string
	for _, g := range in.GrnIDs {
		if g = strings.ToLower(strings.TrimSpace(g)); g != "" && !slices.Contains(grnIDs, g) {
			grnIDs = append(grnIDs, g)
		}
	}
	if len(grnIDs) == 0 {
		return fmt.Errorf("%w: choose at least one goods receipt", ErrInvalidArgument)
	}
	if len(in.Charges) == 0 {
		return fmt.Errorf("%w: add at least one cost", ErrInvalidArgument)
	}
	for _, table := range []string{"landed_cost_receipts", "landed_cost_charges"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE landed_cost_id::text = $1`, id); err != nil {
			return err
		}
	}
	total := decimal.Zero
	for i, c := range in.Charges {
		what := strings.TrimSpace(c.Description)
		if what == "" {
			return fmt.Errorf("%w: say what each cost is for", ErrInvalidArgument)
		}
		amount := decimal.NewFromFloat(c.Amount).Round(2)
		if !amount.IsPositive() {
			return fmt.Errorf("%w: the amount for %s must be more than zero", ErrInvalidArgument, what)
		}
		if c.FXRate < 0 {
			return fmt.Errorf("%w: the exchange rate for %s must be more than zero", ErrInvalidArgument, what)
		}
		currency := currencyOrBase(c.Currency)
		rate := decimal.NewFromFloat(c.FXRate)
		if currency == BaseCurrency() {
			rate = decimal.NewFromInt(1)
		} else if rate.IsZero() {
			var ok bool
			var err error
			if rate, ok, err = p.lookupFXRateToBase(ctx, tx, currency); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("%w: enter what one %s is worth for %s", ErrNoFXRate, currency, what)
			}
		}
		base := toBaseAmount(amount, rate).Round(2)
		if !base.IsPositive() {
			return fmt.Errorf("%w: the amount for %s is too small", ErrInvalidArgument, what)
		}
		total = total.Add(base)
		if _, err := tx.Exec(ctx, `
			INSERT INTO landed_cost_charges (landed_cost_id, position, description, vendor_id, reference, currency, amount, fx_rate_to_base, base_amount)
			VALUES ($1, $2, $3, NULLIF($4, '')::uuid, $5, $6, $7, $8, $9)`,
			id, i, what, strings.TrimSpace(c.VendorID), strings.TrimSpace(c.Reference), currency, amount, rate, base); err != nil {
			return err
		}
	}
	for _, g := range grnIDs {
		if _, err := tx.Exec(ctx, `INSERT INTO landed_cost_receipts (landed_cost_id, grn_id) SELECT $1, g.id FROM grns g WHERE g.id::text = $2`, id, g); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE landed_costs SET basis = $2, notes = $3, total = $4, currency = $5, updated_at = now() WHERE id::text = $1`,
		id, basis, strings.TrimSpace(in.Notes), total, BaseCurrency()); err != nil {
		return err
	}
	_, err := p.shareLandedCost(ctx, tx, id, basis, total, grnIDs)
	return err
}

// shareLandedCost works out and stores each line's share.
func (p *Procurement) shareLandedCost(ctx context.Context, tx pgx.Tx, id, basis string, total decimal.Decimal, grnIDs []string) ([]events.LandedCostReceipt, error) {
	lines, err := p.landedLines(ctx, tx, grnIDs)
	if err != nil {
		return nil, err
	}
	weights, sum := make([]decimal.Decimal, len(lines)), decimal.Zero
	for i, l := range lines {
		if weights[i] = l.value; basis == LandedByQuantity {
			weights[i] = l.qty
			if !strings.EqualFold(l.uom, lines[0].uom) {
				return nil, fmt.Errorf("%w: these goods are counted in different units (%s and %s), so share the cost by value", ErrInvalidArgument, lines[0].uom, l.uom)
			}
		}
		sum = sum.Add(weights[i])
	}
	if !sum.IsPositive() {
		return nil, fmt.Errorf("%w: these goods have no price, so share the cost by quantity", ErrInvalidArgument)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM landed_cost_shares WHERE landed_cost_id::text = $1`, id); err != nil {
		return nil, err
	}
	var out []events.LandedCostReceipt
	for i, amount := range shareOut(total, weights) {
		if _, err := tx.Exec(ctx, `INSERT INTO landed_cost_shares (landed_cost_id, grn_line_id, qty, value, amount) VALUES ($1, $2, $3, $4, $5)`,
			id, lines[i].id, lines[i].qty, lines[i].value, amount); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].GrnID != lines[i].grnID {
			out = append(out, events.LandedCostReceipt{GrnID: lines[i].grnID})
		}
		last := &out[len(out)-1]
		last.Lines = append(last.Lines, events.LandedCostShare{SKU: lines[i].sku, Amount: amount.StringFixed(2)})
	}
	return out, nil
}

// lockLandedCost locks a document and returns where it stands.
func lockLandedCost(ctx context.Context, tx pgx.Tx, id string) (docNo, status, basis string, total decimal.Decimal, err error) {
	err = tx.QueryRow(ctx, `SELECT COALESCE(doc_no, ''), status, basis, total FROM landed_costs WHERE id::text = $1 FOR UPDATE`, id).
		Scan(&docNo, &status, &basis, &total)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

// CreateLandedCost saves a new draft.
func (p *Procurement) CreateLandedCost(ctx context.Context, in LandedCostInput, actor string) (*LandedCost, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var id string
	docNo, err := insertWithPlainDocNo(ctx, tx, "LC", landedCostsDocNoKey, func(q pgx.Tx, docNo string) error {
		return q.QueryRow(ctx, `INSERT INTO landed_costs (doc_no, currency, created_by) VALUES ($1, $2, $3) RETURNING id::text`,
			docNo, BaseCurrency(), strings.TrimSpace(actor)).Scan(&id)
	})
	if err != nil {
		return nil, err
	}
	if err := p.writeLandedCost(ctx, tx, id, in); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "create", id, "landed cost "+docNo); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetLandedCost(ctx, id)
}

// UpdateLandedCost replaces a draft.
func (p *Procurement) UpdateLandedCost(ctx context.Context, id string, in LandedCostInput, actor string) (*LandedCost, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	docNo, status, _, _, err := lockLandedCost(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if status != LandedCostDraft {
		return nil, fmt.Errorf("%w: %s is %s and can no longer be changed", ErrConflict, docNo, strings.ToLower(status))
	}
	if err := p.writeLandedCost(ctx, tx, id, in); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "update", id, "landed cost "+docNo); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetLandedCost(ctx, id)
}

// PostLandedCost sends a draft to the warehouse. The shares are worked out
// again first: goods may have gone back to the supplier since it was saved.
func (p *Procurement) PostLandedCost(ctx context.Context, id, actor string) (*LandedCost, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if p.outbox == nil {
		return nil, fmt.Errorf("%w: the connection to the warehouse is switched off, so this cannot be posted", ErrConflict)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	docNo, status, basis, total, err := lockLandedCost(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if status != LandedCostDraft {
		return nil, fmt.Errorf("%w: %s is already %s", ErrConflict, docNo, strings.ToLower(status))
	}
	rows, err := tx.Query(ctx, `SELECT grn_id::text FROM landed_cost_receipts WHERE landed_cost_id::text = $1`, id)
	if err != nil {
		return nil, err
	}
	grnIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	receipts, err := p.shareLandedCost(ctx, tx, id, basis, total, grnIDs)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE landed_costs SET status = 'Posted', posted_by = $2, posted_at = now(), updated_at = now() WHERE id::text = $1`, id, strings.TrimSpace(actor)); err != nil {
		return nil, err
	}
	key, payload, err := events.BuildLandedCostPosted(id, docNo, BaseCurrency(), total.StringFixed(2), receipts)
	if err != nil {
		return nil, err
	}
	if err := p.outbox.EnqueueTx(ctx, tx, events.TypeLandedCostPosted, key, payload); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "post", id, fmt.Sprintf("landed cost %s, %s %s", docNo, BaseCurrency(), total.StringFixed(2))); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetLandedCost(ctx, id)
}

// CancelLandedCost cancels a draft, or a posted one with the reason; the
// warehouse then takes the cost back out.
func (p *Procurement) CancelLandedCost(ctx context.Context, id, reason, actor string) (*LandedCost, error) {
	id, reason = strings.ToLower(strings.TrimSpace(id)), strings.TrimSpace(reason)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	docNo, status, _, _, err := lockLandedCost(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	switch status {
	case LandedCostCancelled:
		return nil, fmt.Errorf("%w: %s is already cancelled", ErrConflict, docNo)
	case LandedCostPosted:
		if len([]rune(reason)) < 3 {
			return nil, fmt.Errorf("%w: say why %s is being cancelled", ErrInvalidArgument, docNo)
		}
		if p.outbox == nil {
			return nil, fmt.Errorf("%w: the connection to the warehouse is switched off, so this cannot be cancelled", ErrConflict)
		}
		key, payload, err := events.BuildLandedCostCancelled(id, docNo, reason)
		if err != nil {
			return nil, err
		}
		if err := p.outbox.EnqueueTx(ctx, tx, events.TypeLandedCostCancelled, key, payload); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE landed_costs SET status = 'Cancelled', cancelled_by = $2, cancelled_at = now(), cancel_reason = $3, updated_at = now() WHERE id::text = $1`,
		id, strings.TrimSpace(actor), reason); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "cancel", id, strings.TrimSuffix("landed cost "+docNo+": "+reason, ": ")); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetLandedCost(ctx, id)
}

// LandedCostOutcome is warehouse.landed_cost.applied: what the warehouse did
// with the part of a landed cost that fell on one receipt.
type LandedCostOutcome struct {
	LandedCostID    string          `json:"landed_cost_id"`
	GrnID           string          `json:"grn_id"`
	Outcome         string          `json:"outcome"`
	Note            string          `json:"note"`
	StockAmount     decimal.Decimal `json:"stock_amount"`
	UsedAmount      decimal.Decimal `json:"used_amount"`
	UnappliedAmount decimal.Decimal `json:"unapplied_amount"`
}

// RecordLandedCostOutcome keeps the warehouse's answer. When the cost is taken
// back out only the outcome changes: the amounts stay as what was applied. A
// redelivery changes nothing, and a late "applied" does not undo a reversal.
func (p *Procurement) RecordLandedCostOutcome(ctx context.Context, o LandedCostOutcome) error {
	switch o.Outcome {
	case "applied", "not_applied":
		_, err := p.pool.Exec(ctx, `
			UPDATE landed_cost_receipts SET outcome = $3, outcome_note = $4, stock_amount = $5, used_amount = $6, unapplied_amount = $7, outcome_at = now()
			WHERE landed_cost_id::text = $1 AND grn_id::text = $2 AND outcome = ''`,
			o.LandedCostID, o.GrnID, o.Outcome, o.Note, o.StockAmount, o.UsedAmount, o.UnappliedAmount)
		return err
	case "reversed", "cancelled":
		_, err := p.pool.Exec(ctx, `
			UPDATE landed_cost_receipts SET outcome = $3, outcome_at = now() WHERE landed_cost_id::text = $1 AND grn_id::text = $2 AND outcome <> $3`,
			o.LandedCostID, o.GrnID, o.Outcome)
		return err
	}
	return nil
}

const landedCostCols = `l.id::text, COALESCE(l.doc_no, ''), l.status, l.basis, l.currency, l.total::float8, l.notes, l.created_by, l.created_at,
	l.posted_by, l.posted_at, l.cancelled_by, l.cancelled_at, l.cancel_reason`

func scanLandedCost(row pgx.Row) (LandedCost, error) {
	var l LandedCost
	var created time.Time
	var posted, cancelled *time.Time
	err := row.Scan(&l.ID, &l.DocNo, &l.Status, &l.Basis, &l.Currency, &l.Total, &l.Notes, &l.CreatedBy, &created,
		&l.PostedBy, &posted, &l.CancelledBy, &cancelled, &l.CancelReason)
	l.CreatedAt = created.UTC().Format(time.RFC3339)
	if posted != nil {
		l.PostedAt = posted.UTC().Format(time.RFC3339)
	}
	if cancelled != nil {
		l.CancelledAt = cancelled.UTC().Format(time.RFC3339)
	}
	l.Receipts = []LandedCostReceipt{}
	return l, err
}

// landedReceipts reads the receipts of some documents, by document.
func (p *Procurement) landedReceipts(ctx context.Context, ids []string) (map[string][]LandedCostReceipt, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT r.landed_cost_id::text, r.grn_id::text, COALESCE(g.doc_no, ''), COALESCE(po.doc_no, ''), COALESCE(v.name, ''), COALESCE(g.received_date::text, ''),
		       r.outcome, r.outcome_note, r.stock_amount::float8, r.used_amount::float8, r.unapplied_amount::float8
		FROM landed_cost_receipts r JOIN grns g ON g.id = r.grn_id
		LEFT JOIN purchase_orders po ON po.id = g.po_id LEFT JOIN vendors v ON v.id = g.vendor_id
		WHERE r.landed_cost_id::text = ANY($1) ORDER BY g.doc_no`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]LandedCostReceipt{}
	for rows.Next() {
		var id string
		var r LandedCostReceipt
		if err := rows.Scan(&id, &r.GrnID, &r.GrnNo, &r.PoNo, &r.VendorName, &r.Date, &r.Outcome, &r.OutcomeNote, &r.StockAmount, &r.UsedAmount, &r.UnappliedAmount); err != nil {
			return nil, err
		}
		out[id] = append(out[id], r)
	}
	return out, rows.Err()
}

// ListLandedCosts lists documents, newest first, without charges and shares.
func (p *Procurement) ListLandedCosts(ctx context.Context, status, grnID string, limit, offset int) ([]LandedCost, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := p.pool.Query(ctx, `
		SELECT `+landedCostCols+` FROM landed_costs l
		WHERE ($1 = '' OR lower(l.status) = lower($1))
		  AND ($2 = '' OR EXISTS (SELECT 1 FROM landed_cost_receipts r WHERE r.landed_cost_id = l.id AND r.grn_id::text = $2))
		ORDER BY l.created_at DESC, l.id LIMIT $3 OFFSET $4`, strings.TrimSpace(status), strings.ToLower(strings.TrimSpace(grnID)), limit, max(offset, 0))
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (LandedCost, error) { return scanLandedCost(r) })
	if err != nil || len(out) == 0 {
		return []LandedCost{}, err
	}
	ids := make([]string, len(out))
	for i := range out {
		ids[i] = out[i].ID
	}
	receipts, err := p.landedReceipts(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if r := receipts[out[i].ID]; r != nil {
			out[i].Receipts = r
		}
	}
	return out, nil
}

// GetLandedCost reads one document with its charges and shares.
func (p *Procurement) GetLandedCost(ctx context.Context, id string) (*LandedCost, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	l, err := scanLandedCost(p.pool.QueryRow(ctx, `SELECT `+landedCostCols+` FROM landed_costs l WHERE l.id::text = $1 OR lower(l.doc_no) = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	receipts, err := p.landedReceipts(ctx, []string{l.ID})
	if err != nil {
		return nil, err
	}
	l.Receipts = receipts[l.ID]
	rows, err := p.pool.Query(ctx, `
		SELECT c.description, COALESCE(c.vendor_id::text, ''), COALESCE(v.name, ''), c.reference, c.currency, c.amount::float8, c.fx_rate_to_base::float8, c.base_amount::float8
		FROM landed_cost_charges c LEFT JOIN vendors v ON v.id = c.vendor_id WHERE c.landed_cost_id::text = $1 ORDER BY c.position, c.id`, l.ID)
	if err != nil {
		return nil, err
	}
	if l.Charges, err = pgx.CollectRows(rows, pgx.RowToStructByPos[LandedCostCharge]); err != nil {
		return nil, err
	}
	rows, err = p.pool.Query(ctx, `
		SELECT g.id::text, COALESCE(g.doc_no, ''), i.sku, i.name, i.uom, s.qty::float8, round(s.value, 2)::float8, s.amount::float8,
		       COALESCE(round(s.amount / NULLIF(s.qty, 0), 4), 0)::float8
		FROM landed_cost_shares s JOIN grn_lines gl ON gl.id = s.grn_line_id JOIN grns g ON g.id = gl.grn_id JOIN items i ON i.id = gl.item_id
		WHERE s.landed_cost_id::text = $1 ORDER BY g.doc_no, gl.id`, l.ID)
	if err != nil {
		return nil, err
	}
	l.Shares, err = pgx.CollectRows(rows, pgx.RowToStructByPos[LandedCostShare])
	return &l, err
}
