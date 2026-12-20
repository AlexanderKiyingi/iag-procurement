package repo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/events"
)

// Supplier returns (plan 2.3, migration 060). A return sends received goods
// back. Sending it is what changes things elsewhere: warehouse takes the stock
// out, finance reverses the receipt's accrual (both through
// procurement.return.posted), and here the order's received quantity and the
// budget's spend come down.

const supplierReturnsDocNoKey = "supplier_returns_doc_no_key"

// Return statuses.
const (
	ReturnDraft     = "Draft"
	ReturnApproved  = "Approved"
	ReturnSent      = "Sent"
	ReturnSettled   = "Settled"
	ReturnCancelled = "Cancelled"
)

// Return outcomes: the supplier replaces the goods, or the part is closed.
const (
	OutcomeReplace = "replace"
	OutcomeClose   = "close"
)

var returnReasons = map[string]bool{"damaged": true, "wrong_item": true, "failed_quality": true, "over_delivered": true, "expired": true}

// SupplierReturnLineInput names what goes back: the received line (by id, or by
// item and order line) and why.
type SupplierReturnLineInput struct {
	GrnLineID int     `json:"grnLineId"`
	ItemID    string  `json:"itemId"`
	PoLineID  *int    `json:"poLineId"`
	Qty       float64 `json:"qty"`
	Reason    string  `json:"reason"`
	Notes     string  `json:"notes"`
}

// SupplierReturnInput creates a return against a posted receipt.
type SupplierReturnInput struct {
	GrnID   string                    `json:"grnId"`
	Outcome string                    `json:"outcome"`
	Notes   string                    `json:"notes"`
	Lines   []SupplierReturnLineInput `json:"lines"`
}

// SupplierReturnLine is a stored return line.
type SupplierReturnLine struct {
	ID        int     `json:"id"`
	GrnLineID int     `json:"grnLineId"`
	ItemID    string  `json:"itemId"`
	PoLineID  *int    `json:"poLineId,omitempty"`
	Qty       float64 `json:"qty"`
	UnitPrice float64 `json:"unitPrice"`
	Reason    string  `json:"reason"`
	Notes     string  `json:"notes"`
}

// SupplierReturn is a return with its lines and the claim notes raised for it.
type SupplierReturn struct {
	ID          string               `json:"id"`
	DocNo       string               `json:"docNo"`
	GrnID       string               `json:"grnId"`
	GrnDocNo    string               `json:"grnDocNo"`
	PoID        *string              `json:"poId"`
	VendorID    string               `json:"vendorId"`
	Status      string               `json:"status"`
	Outcome     string               `json:"outcome"`
	Currency    string               `json:"currency"`
	Total       float64              `json:"total"`
	Notes       string               `json:"notes"`
	CreatedBy   string               `json:"createdBy"`
	ApprovedBy  string               `json:"approvedBy,omitempty"`
	ApprovedAt  string               `json:"approvedAt,omitempty"`
	SentBy      string               `json:"sentBy,omitempty"`
	SentAt      string               `json:"sentAt,omitempty"`
	SettledAt   string               `json:"settledAt,omitempty"`
	CancelledAt string               `json:"cancelledAt,omitempty"`
	CreatedAt   string               `json:"createdAt"`
	Lines       []SupplierReturnLine `json:"lines"`
	ClaimNotes  []ClaimNote          `json:"claimNotes,omitempty"`
}

const supplierReturnCols = `r.id::text, COALESCE(r.doc_no, ''), r.grn_id::text, COALESCE(g.doc_no, ''), r.po_id::text, r.vendor_id::text,
	r.status, r.outcome, r.currency, r.total, r.notes, r.created_by, r.approved_by, r.approved_at, r.sent_by, r.sent_at,
	r.settled_at, r.cancelled_at, r.created_at`

func scanSupplierReturn(row pgx.Row) (SupplierReturn, error) {
	var r SupplierReturn
	var approved, sent, settled, cancelled *time.Time
	var created time.Time
	err := row.Scan(&r.ID, &r.DocNo, &r.GrnID, &r.GrnDocNo, &r.PoID, &r.VendorID, &r.Status, &r.Outcome, &r.Currency, &r.Total,
		&r.Notes, &r.CreatedBy, &r.ApprovedBy, &approved, &r.SentBy, &sent, &settled, &cancelled, &created)
	if err != nil {
		return r, err
	}
	ts := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	r.ApprovedAt, r.SentAt, r.SettledAt, r.CancelledAt = ts(approved), ts(sent), ts(settled), ts(cancelled)
	r.CreatedAt = created.UTC().Format(time.RFC3339)
	r.Lines = []SupplierReturnLine{}
	return r, nil
}

// lockReturn locks the receipt a return belongs to and then the return, in the
// platform's lock order (receipt, then order, then budget), and reads it.
func lockReturn(ctx context.Context, tx pgx.Tx, id string) (SupplierReturn, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	var grnID string
	err := tx.QueryRow(ctx, `SELECT grn_id::text FROM supplier_returns WHERE id::text = $1`, id).Scan(&grnID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SupplierReturn{}, ErrNotFound
	}
	if err != nil {
		return SupplierReturn{}, err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM grns WHERE id::text = $1 FOR UPDATE`, grnID); err != nil {
		return SupplierReturn{}, err
	}
	r, err := scanSupplierReturn(tx.QueryRow(ctx, `
		SELECT `+supplierReturnCols+` FROM supplier_returns r JOIN grns g ON g.id = r.grn_id
		WHERE r.id::text = $1 FOR UPDATE OF r`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func loadReturnLines(ctx context.Context, q querier, returnID string) ([]SupplierReturnLine, error) {
	rows, err := q.Query(ctx, `
		SELECT id, grn_line_id, item_id::text, po_line_id, qty, unit_price, reason, notes
		FROM supplier_return_lines WHERE return_id::text = $1 ORDER BY id`, returnID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (l SupplierReturnLine, err error) {
		err = r.Scan(&l.ID, &l.GrnLineID, &l.ItemID, &l.PoLineID, &l.Qty, &l.UnitPrice, &l.Reason, &l.Notes)
		return
	})
	if out == nil {
		out = []SupplierReturnLine{}
	}
	return out, err
}

// returnLineCheck is a validated return line.
type returnLineCheck struct {
	grnLineID int
	itemID    string
	poLineID  *int
	qty       float64
	price     float64
	reason    string
	notes     string
}

// checkReturnLines ties each requested line to a received line of the receipt
// and keeps the total returned of each within what was received. exclude is a
// return being edited, whose own lines do not count against itself. The caller
// holds the receipt's lock.
func checkReturnLines(ctx context.Context, tx pgx.Tx, grnID, exclude string, in []SupplierReturnLineInput) ([]returnLineCheck, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("%w: a return needs at least one line", ErrInvalidArgument)
	}
	type recv struct {
		id             int
		item, name     string
		poLine         *int
		qty, price, rt decimal.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT gl.id, gl.item_id::text, i.name, gl.po_line_id, gl.qty, gl.unit_price,
		       COALESCE((SELECT SUM(rl.qty) FROM supplier_return_lines rl JOIN supplier_returns r ON r.id = rl.return_id
		                 WHERE rl.grn_line_id = gl.id AND r.status <> 'Cancelled' AND r.id::text <> $2), 0)
		FROM grn_lines gl JOIN items i ON i.id = gl.item_id WHERE gl.grn_id::text = $1 ORDER BY gl.id`, grnID, exclude)
	if err != nil {
		return nil, err
	}
	received, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x recv, err error) {
		err = r.Scan(&x.id, &x.item, &x.name, &x.poLine, &x.qty, &x.price, &x.rt)
		return
	})
	if err != nil {
		return nil, err
	}
	if len(received) == 0 {
		return nil, fmt.Errorf("%w: this receipt has no lines to return", ErrInvalidArgument)
	}
	asked := map[int]decimal.Decimal{}
	var out []returnLineCheck
	for _, l := range in {
		reason := strings.ToLower(strings.TrimSpace(l.Reason))
		if !returnReasons[reason] {
			return nil, fmt.Errorf("%w: the reason for a return must be damaged, wrong_item, failed_quality, over_delivered or expired", ErrInvalidArgument)
		}
		if !(l.Qty > 0) {
			return nil, fmt.Errorf("%w: the quantity returned must be more than zero", ErrInvalidArgument)
		}
		var hit *recv
		switch {
		case l.GrnLineID != 0:
			for i := range received {
				if received[i].id == l.GrnLineID {
					hit = &received[i]
				}
			}
			if hit == nil {
				return nil, fmt.Errorf("%w: a returned line is not on this receipt", ErrInvalidArgument)
			}
		default:
			var cands []*recv
			for i := range received {
				r := &received[i]
				if r.item != strings.ToLower(strings.TrimSpace(l.ItemID)) {
					continue
				}
				if l.PoLineID != nil && (r.poLine == nil || *r.poLine != *l.PoLineID) {
					continue
				}
				cands = append(cands, r)
			}
			if len(cands) == 0 {
				return nil, fmt.Errorf("%w: a returned line is not on this receipt", ErrInvalidArgument)
			}
			if len(cands) > 1 {
				return nil, fmt.Errorf("%w: %s was received on more than one line; say which line is going back", ErrInvalidArgument, cands[0].name)
			}
			hit = cands[0]
		}
		asked[hit.id] = asked[hit.id].Add(decimal.NewFromFloat(l.Qty))
		if left := hit.qty.Sub(hit.rt); asked[hit.id].GreaterThan(left) {
			return nil, fmt.Errorf("%w: %s: %s received and %s already returned, so at most %s can go back, not %s",
				ErrConflict, hit.name, hit.qty, hit.rt, decimal.Max(left, decimal.Zero), asked[hit.id])
		}
		price, _ := hit.price.Float64()
		out = append(out, returnLineCheck{grnLineID: hit.id, itemID: hit.item, poLineID: hit.poLine, qty: l.Qty, price: price,
			reason: reason, notes: strings.TrimSpace(l.Notes)})
	}
	return out, nil
}

func returnOutcome(o string) (string, error) {
	switch s := strings.ToLower(strings.TrimSpace(o)); s {
	case "":
		return OutcomeReplace, nil
	case OutcomeReplace, OutcomeClose:
		return s, nil
	}
	return "", fmt.Errorf("%w: the outcome must be replace or close", ErrInvalidArgument)
}

func insertReturnLines(ctx context.Context, tx pgx.Tx, returnID string, lines []returnLineCheck) (total float64, err error) {
	for _, l := range lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO supplier_return_lines (return_id, grn_line_id, item_id, po_line_id, qty, unit_price, reason, notes)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, returnID, l.grnLineID, l.itemID, l.poLineID, l.qty, l.price, l.reason, l.notes); err != nil {
			return 0, err
		}
		total += l.qty * l.price
	}
	return total, nil
}

// CreateSupplierReturn starts a Draft return against a posted receipt.
func (p *Procurement) CreateSupplierReturn(ctx context.Context, in SupplierReturnInput, actor string) (*SupplierReturn, error) {
	outcome, err := returnOutcome(in.Outcome)
	if err != nil {
		return nil, err
	}
	grnID := strings.ToLower(strings.TrimSpace(in.GrnID))
	if grnID == "" {
		return nil, fmt.Errorf("%w: grnId is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var status, grnNo, poID, vendorID string
	err = tx.QueryRow(ctx, `SELECT status, COALESCE(doc_no, ''), COALESCE(po_id::text, ''), vendor_id::text FROM grns WHERE id::text = $1 FOR UPDATE`, grnID).
		Scan(&status, &grnNo, &poID, &vendorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !grnPosted(status) {
		return nil, fmt.Errorf("%w: receipt %s is not posted, so nothing has been received to send back", ErrConflict, orID(grnNo, grnID))
	}
	lines, err := checkReturnLines(ctx, tx, grnID, "", in.Lines)
	if err != nil {
		return nil, err
	}
	currency := BaseCurrency()
	if poID != "" {
		var c string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(currency, '') FROM purchase_orders WHERE id::text = $1`, poID).Scan(&c); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		currency = currencyOrBase(c)
	}
	var id string
	docNo, err := insertWithPlainDocNo(ctx, tx, "RTN", supplierReturnsDocNoKey, func(q pgx.Tx, docNo string) error {
		return q.QueryRow(ctx, `
			INSERT INTO supplier_returns (doc_no, grn_id, po_id, vendor_id, outcome, currency, notes, created_by)
			VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8) RETURNING id::text`,
			docNo, grnID, poID, vendorID, outcome, currency, strings.TrimSpace(in.Notes), strings.TrimSpace(actor)).Scan(&id)
	})
	if err != nil {
		return nil, err
	}
	total, err := insertReturnLines(ctx, tx, id, lines)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET total = $2 WHERE id::text = $1`, id, total); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "create", id, fmt.Sprintf("return %s of receipt %s, %s %.2f", docNo, orID(grnNo, grnID), currency, total)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetSupplierReturn(ctx, id)
}

func orID(docNo, id string) string {
	if strings.TrimSpace(docNo) != "" {
		return docNo
	}
	return "(no number)"
}

// SupplierReturnPatch edits a Draft return. Nil leaves a field alone.
type SupplierReturnPatch struct {
	Outcome *string                    `json:"outcome"`
	Notes   *string                    `json:"notes"`
	Lines   *[]SupplierReturnLineInput `json:"lines"`
}

// UpdateSupplierReturn edits a return that is still a Draft.
func (p *Procurement) UpdateSupplierReturn(ctx context.Context, id string, patch SupplierReturnPatch, actor string) (*SupplierReturn, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	r, err := lockReturn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if r.Status != ReturnDraft {
		return nil, fmt.Errorf("%w: return %s is %s; only a draft can be changed", ErrConflict, r.DocNo, strings.ToLower(r.Status))
	}
	if patch.Outcome != nil {
		o, err := returnOutcome(*patch.Outcome)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET outcome = $2 WHERE id::text = $1`, r.ID, o); err != nil {
			return nil, err
		}
	}
	if patch.Notes != nil {
		if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET notes = $2 WHERE id::text = $1`, r.ID, strings.TrimSpace(*patch.Notes)); err != nil {
			return nil, err
		}
	}
	if patch.Lines != nil {
		lines, err := checkReturnLines(ctx, tx, r.GrnID, r.ID, *patch.Lines)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM supplier_return_lines WHERE return_id::text = $1`, r.ID); err != nil {
			return nil, err
		}
		total, err := insertReturnLines(ctx, tx, r.ID, lines)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET total = $2 WHERE id::text = $1`, r.ID, total); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET updated_at = NOW() WHERE id::text = $1`, r.ID); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "update", r.ID, "return "+r.DocNo+" changed"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetSupplierReturn(ctx, r.ID)
}

// ApproveSupplierReturn moves a Draft to Approved. Another person than the one
// who drew it up must approve it.
func (p *Procurement) ApproveSupplierReturn(ctx context.Context, id, actor string) (*SupplierReturn, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	r, err := lockReturn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if r.Status != ReturnDraft {
		return nil, fmt.Errorf("%w: return %s is %s, not a draft", ErrConflict, r.DocNo, strings.ToLower(r.Status))
	}
	if sameActor(r.CreatedBy, actor) {
		return nil, fmt.Errorf("%w: you drew up return %s; another person must approve it", ErrForbidden, r.DocNo)
	}
	// Quantities are checked again: what was received cannot have shrunk, but a
	// draft that was edited around another return must still fit.
	in := make([]SupplierReturnLineInput, 0, len(r.Lines))
	lines, err := loadReturnLines(ctx, tx, r.ID)
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		in = append(in, SupplierReturnLineInput{GrnLineID: l.GrnLineID, Qty: l.Qty, Reason: l.Reason})
	}
	if _, err := checkReturnLines(ctx, tx, r.GrnID, r.ID, in); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET status = 'Approved', approved_by = $2, approved_at = NOW(), updated_at = NOW() WHERE id::text = $1`,
		r.ID, strings.TrimSpace(actor)); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "approve", r.ID, "return "+r.DocNo+" approved"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetSupplierReturn(ctx, r.ID)
}

// CancelSupplierReturn drops a return that has not been sent. A sent return has
// already changed stock and the books, so it cannot be cancelled.
func (p *Procurement) CancelSupplierReturn(ctx context.Context, id, actor string) (*SupplierReturn, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	r, err := lockReturn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if r.Status != ReturnDraft && r.Status != ReturnApproved {
		return nil, fmt.Errorf("%w: return %s is %s and can no longer be cancelled", ErrConflict, r.DocNo, strings.ToLower(r.Status))
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET status = 'Cancelled', cancelled_at = NOW(), updated_at = NOW() WHERE id::text = $1`, r.ID); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "cancel", r.ID, "return "+r.DocNo+" cancelled"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetSupplierReturn(ctx, r.ID)
}

// SettleSupplierReturn closes a Sent return once the supplier has replaced the
// goods or credited them. It changes no quantity or money.
func (p *Procurement) SettleSupplierReturn(ctx context.Context, id, actor string) (*SupplierReturn, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	r, err := lockReturn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if r.Status != ReturnSent {
		return nil, fmt.Errorf("%w: return %s is %s; only a sent return can be settled", ErrConflict, r.DocNo, strings.ToLower(r.Status))
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET status = 'Settled', settled_at = NOW(), updated_at = NOW() WHERE id::text = $1`, r.ID); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "settle", r.ID, "return "+r.DocNo+" settled"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetSupplierReturn(ctx, r.ID)
}

// SendSupplierReturn sends an Approved return: the goods leave. In one
// transaction the order's received quantity and the budget's spend come down,
// the event that makes warehouse and finance follow is queued, and a claim note
// is raised for any invoice that already billed these goods.
func (p *Procurement) SendSupplierReturn(ctx context.Context, id, actor string) (*SupplierReturn, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	r, err := lockReturn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if r.Status != ReturnApproved {
		return nil, fmt.Errorf("%w: return %s is %s; only an approved return can be sent", ErrConflict, r.DocNo, strings.ToLower(r.Status))
	}
	if r.Lines, err = loadReturnLines(ctx, tx, r.ID); err != nil {
		return nil, err
	}
	var value decimal.Decimal
	for _, l := range r.Lines {
		value = value.Add(decimal.NewFromFloat(l.Qty).Mul(decimal.NewFromFloat(l.UnitPrice)))
	}
	poID := deref(r.PoID)
	if poID != "" {
		if err := p.applyReturnToOrder(ctx, tx, &r, value); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET status = 'Sent', sent_by = $2, sent_at = NOW(), updated_at = NOW() WHERE id::text = $1`,
		r.ID, strings.TrimSpace(actor)); err != nil {
		return nil, err
	}
	if err := p.enqueueReturnPosted(ctx, tx, &r); err != nil {
		return nil, err
	}
	if _, err := p.raiseClaimNotesTx(ctx, tx, &r, actor); err != nil {
		return nil, err
	}
	if poID != "" {
		if err := p.refreshInvoiceMatchesForPO(ctx, tx, poID); err != nil {
			return nil, err
		}
	}
	if err := p.auditTx(ctx, tx, actor, "send", r.ID, fmt.Sprintf("return %s sent (%s, %s %.2f)", r.DocNo, r.Outcome, r.Currency, r.Total)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetSupplierReturn(ctx, r.ID)
}

// applyReturnToOrder lowers what the order counts as received and what the
// budget counts as spent. The receipt is locked; the order and then the budget
// are locked here.
//
// replace: the value goes back from spent to committed and the order is open for
// it again. close: the value goes back to the budget and the order stops
// expecting those goods (po_lines.closed_qty), so spent_recognized stays and the
// order's open value (total less recognised) falls by the same amount.
func (p *Procurement) applyReturnToOrder(ctx context.Context, tx pgx.Tx, r *SupplierReturn, value decimal.Decimal) error {
	poID := deref(r.PoID)
	var budgetID string
	err := tx.QueryRow(ctx, `SELECT COALESCE(budget_id::text, '') FROM purchase_orders WHERE id::text = $1 FOR UPDATE`, poID).Scan(&budgetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var recognized bool
	var recognizedAmount decimal.Decimal
	var qtyApplied bool
	if err := tx.QueryRow(ctx, `SELECT budget_recognized, recognized_amount, received_qty_applied FROM grns WHERE id::text = $1`, r.GrnID).
		Scan(&recognized, &recognizedAmount, &qtyApplied); err != nil {
		return err
	}
	closing := r.Outcome == OutcomeClose
	if qtyApplied {
		for _, l := range r.Lines {
			poLine := l.PoLineID
			if poLine == nil {
				// A receipt from before order lines were recorded: the item names it.
				var id int
				err := tx.QueryRow(ctx, `SELECT id FROM po_lines WHERE po_id::text = $1 AND item_id::text = $2 ORDER BY id LIMIT 1`, poID, l.ItemID).Scan(&id)
				if errors.Is(err, pgx.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				poLine = &id
			}
			if _, err := tx.Exec(ctx, `
				UPDATE po_lines SET received_qty = GREATEST(received_qty - $3, 0),
				                    closed_qty = closed_qty + CASE WHEN $4 THEN $3 ELSE 0 END
				WHERE id = $1 AND po_id::text = $2`, *poLine, poID, l.Qty, closing); err != nil {
				return err
			}
		}
	}
	if recognized {
		var already decimal.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(budget_released), 0) FROM supplier_returns
			WHERE grn_id::text = $1 AND status IN ('Sent', 'Settled') AND id::text <> $2`, r.GrnID, r.ID).Scan(&already); err != nil {
			return err
		}
		amt := decimal.Min(value, recognizedAmount.Sub(already))
		if amt.IsPositive() {
			if strings.TrimSpace(budgetID) != "" {
				base, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", poID, amt, false)
				if err != nil {
					return err
				}
				toCommitted := decimal.Zero
				if !closing {
					toCommitted = base
				}
				if _, err := tx.Exec(ctx, `
					UPDATE budgets
					SET spent = GREATEST(spent - $2, 0),
					    committed = committed + $3,
					    remaining = allocated - pre_committed - (committed + $3) - GREATEST(spent - $2, 0)
					WHERE id = $1`, budgetID, base, toCommitted); err != nil {
					return err
				}
				if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID); err != nil {
					return err
				}
			}
			if !closing {
				if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET spent_recognized = GREATEST(spent_recognized - $2, 0) WHERE id::text = $1`, poID, amt); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE supplier_returns SET budget_released = $2 WHERE id::text = $1`, r.ID, amt); err != nil {
				return err
			}
		}
	}
	return p.recomputePOReceiptStatus(ctx, tx, poID)
}

// assertNoReturns refuses to un-post or delete a receipt that has a return, or
// to change its lines: the return's quantities and the stock that went back
// depend on it.
func assertNoReturns(ctx context.Context, q querier, grnID string) error {
	var docNo, status string
	err := q.QueryRow(ctx, `
		SELECT COALESCE(doc_no, ''), status FROM supplier_returns
		WHERE grn_id::text = $1 AND status <> 'Cancelled'
		ORDER BY (status IN ('Sent', 'Settled')) DESC, created_at LIMIT 1`, strings.TrimSpace(grnID)).Scan(&docNo, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status == ReturnSent || status == ReturnSettled {
		return fmt.Errorf("%w: goods from this receipt went back to the supplier on return %s, so it cannot be un-posted, changed or deleted", ErrConflict, docNo)
	}
	return fmt.Errorf("%w: return %s is open against this receipt; cancel it first", ErrConflict, docNo)
}

// enqueueReturnPosted queues procurement.return.posted in the sending
// transaction. The value is the lines at the receipt's cost, split as
// grn.posted splits it, so finance can reverse exactly what it accrued.
func (p *Procurement) enqueueReturnPosted(ctx context.Context, tx pgx.Tx, r *SupplierReturn) error {
	if p.outbox == nil {
		return nil
	}
	poID := deref(r.PoID)
	out := events.ReturnPosted{ReturnID: r.ID, ReturnNo: r.DocNo, GrnID: r.GrnID, PoID: poID, VendorID: r.VendorID, Outcome: r.Outcome, Currency: r.Currency}
	var value, stock decimal.Decimal
	var qty float64
	for _, l := range r.Lines {
		var fin, sku, uom string
		var stockable bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(finance_item_id::text, ''), sku, uom, stockable FROM items WHERE id::text = $1`, l.ItemID).
			Scan(&fin, &sku, &uom, &stockable); err != nil {
			return err
		}
		v := decimal.NewFromFloat(l.Qty).Mul(decimal.NewFromFloat(l.UnitPrice))
		value = value.Add(v)
		if stockable {
			stock = stock.Add(v)
		}
		qty += l.Qty
		pl := 0
		if l.PoLineID != nil {
			pl = *l.PoLineID
		}
		out.Lines = append(out.Lines, events.ReturnPostedLine{FinanceItemID: fin, SKU: sku, UOM: uom, Qty: l.Qty, UnitPrice: l.UnitPrice, PoLineID: pl, Reason: l.Reason})
	}
	if value.IsPositive() {
		out.Value, out.InventoryValue = value.StringFixed(2), stock.StringFixed(2)
	} else {
		out.Value = "0.00"
	}
	out.Quantity = strconv.FormatFloat(qty, 'f', -1, 64)
	if poID != "" {
		var dept string
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(btrim(r.dept), ''), NULLIF(btrim(b.dept), ''), '')
			FROM purchase_orders po
			LEFT JOIN requisitions r ON r.id = po.requisition_id
			LEFT JOIN budgets b ON b.id = po.budget_id
			WHERE po.id::text = $1`, poID).Scan(&dept)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out.Dept = CanonicalDeptCode(dept)
	}
	key, payload, err := events.BuildReturnPosted(out)
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeReturnPosted, key, payload)
}

// GetSupplierReturn reads one return with its lines and claim notes.
func (p *Procurement) GetSupplierReturn(ctx context.Context, id string) (*SupplierReturn, error) {
	r, err := scanSupplierReturn(p.pool.QueryRow(ctx, `
		SELECT `+supplierReturnCols+` FROM supplier_returns r JOIN grns g ON g.id = r.grn_id WHERE r.id::text = $1`,
		strings.ToLower(strings.TrimSpace(id))))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if r.Lines, err = loadReturnLines(ctx, p.pool, r.ID); err != nil {
		return nil, err
	}
	if r.ClaimNotes, err = loadClaimNotes(ctx, p.pool, `c.return_id::text = $1`, r.ID); err != nil {
		return nil, err
	}
	return &r, nil
}

// ListSupplierReturns lists returns, newest first, filtered by status, receipt
// or order (any may be blank).
func (p *Procurement) ListSupplierReturns(ctx context.Context, status, grnID, poID string, limit, offset int) ([]SupplierReturn, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := p.pool.Query(ctx, `
		SELECT `+supplierReturnCols+` FROM supplier_returns r JOIN grns g ON g.id = r.grn_id
		WHERE ($1 = '' OR lower(r.status) = lower($1)) AND ($2 = '' OR r.grn_id::text = $2) AND ($3 = '' OR r.po_id::text = $3)
		ORDER BY r.created_at DESC, r.id LIMIT $4 OFFSET $5`,
		strings.TrimSpace(status), strings.ToLower(strings.TrimSpace(grnID)), strings.ToLower(strings.TrimSpace(poID)), limit, offset)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SupplierReturn, error) { return scanSupplierReturn(r) })
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Lines, err = loadReturnLines(ctx, p.pool, out[i].ID); err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = []SupplierReturn{}
	}
	return out, nil
}
