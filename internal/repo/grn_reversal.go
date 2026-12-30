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
	"iag-procurement/backend/internal/models"
)

// GrnReversed is the status of a posted service receipt that was reversed
// (migration 076). It is final: the receipt is kept for audit and never
// posted, edited or deleted again.
const GrnReversed = "Reversed"

// ReverseServiceReceipt reverses a posted receipt whose lines are all services
// (plan P3). A service cannot be sent back to the supplier, so this is how a
// receipt of work that was not done, or not done right, is corrected:
//
//   - the order's received quantity and the budget's spend come back off, as an
//     un-post did (the order expects the work again; cancel it if it will not
//     come);
//   - finance reverses the GR/IR accrual through procurement.return.posted,
//     with kind receipt_reversal and no lines, so warehouse does nothing;
//   - the receipt becomes Reversed, with who, when and why.
//
// Refused while an invoice for the receipt or its order is recorded here
// (finance's credit note is then the correction), for goods (a supplier return
// sends them back), and for anything not posted.
func (p *Procurement) ReverseServiceReceipt(ctx context.Context, id, reason, actor string) (*models.Grn, error) {
	id = strings.TrimSpace(id)
	reason = strings.TrimSpace(reason)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if len([]rune(reason)) < 3 {
		return nil, fmt.Errorf("%w: say why the receipt is being reversed", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var g models.Grn
	var poID *string
	err = tx.QueryRow(ctx, `SELECT id::text, COALESCE(doc_no, ''), po_id::text, vendor_id::text, status FROM grns WHERE id::text = $1 FOR UPDATE`, id).
		Scan(&g.ID, &g.DocNo, &poID, &g.VendorID, &g.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	g.PoID = poID
	label := g.DocNo
	if label == "" {
		label = "this receipt"
	}
	if strings.EqualFold(g.Status, GrnReversed) {
		return nil, fmt.Errorf("%w: %s is already reversed", ErrConflict, label)
	}
	if !grnPosted(g.Status) {
		return nil, fmt.Errorf("%w: %s is %s; only a posted receipt can be reversed", ErrConflict, label, strings.ToLower(g.Status))
	}

	var goods, services int
	var value decimal.Decimal
	var qty float64
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE item_id IS NOT NULL), count(*) FILTER (WHERE item_id IS NULL),
		       COALESCE(SUM(qty * unit_price), 0)::numeric, COALESCE(SUM(qty), 0)::float8
		FROM grn_lines WHERE grn_id::text = $1`, g.ID).Scan(&goods, &services, &value, &qty); err != nil {
		return nil, err
	}
	if goods > 0 {
		return nil, fmt.Errorf("%w: %s has goods on it; send goods back on a supplier return instead", ErrConflict, label)
	}
	if services == 0 {
		return nil, fmt.Errorf("%w: %s has no service lines to reverse", ErrConflict, label)
	}

	po := deref(poID)
	var invoiceNo string
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(invoice_no, ''), 'an invoice') FROM invoices
		WHERE (grn_id::text = $1 OR ($2 <> '' AND po_id::text = $2))
		  AND lower(btrim(status)) NOT IN ('cancelled', 'canceled', 'rejected', 'void')
		ORDER BY invoice_no LIMIT 1`, g.ID, po).Scan(&invoiceNo)
	if err == nil {
		return nil, fmt.Errorf("%w: %s is recorded against this order; ask Finance for a credit note instead of reversing the receipt", ErrConflict, invoiceNo)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	// Undo what posting did to the order and the budget, as an un-post did.
	g.Status = GrnReversed
	if err := p.recognizePOSpendOnReceipt(ctx, tx, &g); err != nil {
		return nil, err
	}
	actor = strings.TrimSpace(actor)
	if _, err := tx.Exec(ctx, `
		UPDATE grns SET status = $2, reversed_by = $3, reversed_at = now(), reversal_reason = $4
		WHERE id::text = $1`, g.ID, GrnReversed, actor, reason); err != nil {
		return nil, err
	}
	if err := p.enqueueReceiptReversed(ctx, tx, &g, value, qty, reason); err != nil {
		return nil, err
	}
	if err := p.refreshInvoiceMatchesForPO(ctx, tx, po); err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, actor, "reverse", g.ID, fmt.Sprintf("receipt %s reversed: %s", label, reason)); err != nil {
		return nil, err
	}
	if g.Lines, err = loadGrnLines(ctx, tx, g.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &g, nil
}

// enqueueReceiptReversed tells finance to reverse the receipt's GR/IR accrual:
// procurement.return.posted with the receipt's value (all expense, services
// never capitalise), kind receipt_reversal and no lines.
func (p *Procurement) enqueueReceiptReversed(ctx context.Context, tx pgx.Tx, g *models.Grn, value decimal.Decimal, qty float64, reason string) error {
	if p.outbox == nil {
		return nil
	}
	poID := deref(g.PoID)
	out := events.ReturnPosted{
		ReturnID: "grn-reversal:" + g.ID, ReturnNo: strings.TrimSpace(g.DocNo + " reversal"),
		GrnID: g.ID, PoID: poID, VendorID: g.VendorID, Outcome: OutcomeReplace,
		Kind: events.ReturnKindReceiptReversal, Reason: reason,
		Quantity: strconv.FormatFloat(qty, 'f', -1, 64),
	}
	if value.IsPositive() {
		out.Value, out.InventoryValue = value.StringFixed(2), "0.00"
	} else {
		out.Value = "0.00"
	}
	out.Currency = BaseCurrency()
	if poID != "" {
		var currency, dept string
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(po.currency, ''), COALESCE(NULLIF(btrim(r.dept), ''), NULLIF(btrim(b.dept), ''), '')
			FROM purchase_orders po
			LEFT JOIN requisitions r ON r.id = po.requisition_id
			LEFT JOIN budgets b ON b.id = po.budget_id
			WHERE po.id::text = $1`, poID).Scan(&currency, &dept)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out.Currency = currencyOrBase(currency)
		out.Dept = CanonicalDeptCode(dept)
	}
	key, payload, err := events.BuildReturnPosted(out)
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeReturnPosted, key, payload)
}

// assertGrnStatusChange refuses any change to a reversed receipt: it is kept
// for the record as it was reversed. next is the requested status (nil:
// unchanged).
func assertGrnStatusChange(prev string, next *string) error {
	if strings.EqualFold(strings.TrimSpace(prev), GrnReversed) {
		return fmt.Errorf("%w: this receipt was reversed and can no longer be changed", ErrConflict)
	}
	if next != nil && strings.EqualFold(strings.TrimSpace(*next), GrnReversed) {
		return fmt.Errorf("%w: use Reverse receipt to reverse a receipt", ErrConflict)
	}
	return nil
}

// undoPostedReceipt says how a posted receipt is undone: by a record of its
// own that Finance and the warehouse are told about, never by changing or
// deleting the receipt they already booked.
const undoPostedReceipt = "reverse it if it was for services, or send the goods back on a supplier return"

// assertGrnDeletable refuses to delete a posted or reversed receipt. Finance
// accrued a posted receipt and the warehouse took its goods in; deleting it
// here would leave both booked with nothing behind them.
func assertGrnDeletable(status string) error {
	if strings.EqualFold(strings.TrimSpace(status), GrnReversed) {
		return fmt.Errorf("%w: a reversed receipt is kept for the record and cannot be deleted", ErrConflict)
	}
	if grnPosted(status) {
		return fmt.Errorf("%w: a posted receipt cannot be deleted; %s", ErrConflict, undoPostedReceipt)
	}
	return nil
}

// assertPostedGrnEdit keeps a posted receipt as Finance and the warehouse
// were told it. It stays Posted, and its supplier, order, receipt date and
// store do not change; notes and who received it may still be corrected
// (its lines are locked elsewhere). A value sent back unchanged is not a
// change: forms send the whole record.
func assertPostedGrnEdit(prevVendor string, prevPO *string, prevDate *time.Time, prevWarehouse string,
	vendorID, poID *string, receivedDate **time.Time, status, warehouse *string) error {
	if status != nil {
		if c := canonicalGrnStatus(*status); c != "" && c != "Posted" {
			return fmt.Errorf("%w: a posted receipt cannot be un-posted; %s", ErrConflict, undoPostedReceipt)
		}
	}
	same := func(a, b string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) }
	field := ""
	switch {
	case vendorID != nil && !same(*vendorID, prevVendor):
		field = "supplier"
	case poID != nil && !same(*poID, deref(prevPO)):
		field = "order"
	case receivedDate != nil && receiptDay(*receivedDate) != receiptDay(prevDate):
		field = "receipt date"
	case warehouse != nil && !same(*warehouse, prevWarehouse):
		field = "store"
	}
	if field != "" {
		return fmt.Errorf("%w: the %s of a posted receipt cannot be changed; %s, then record it again", ErrConflict, field, undoPostedReceipt)
	}
	return nil
}

func receiptDay(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2006-01-02")
}
