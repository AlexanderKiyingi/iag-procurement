package repo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
)

// Supplier self-service (frontend plan decision D3, migration 047).
//
// Every portal call carries the caller's own vendor id, resolved from the
// token by the handler; a record that belongs to another vendor answers
// ErrNotFound, so the portal never confirms that someone else's order exists.

// SupplierSubmittedStatus is a supplier's invoice waiting for a buyer. It is
// outside the approval flow: ApproveInvoice refuses it, the generic PATCH
// cannot move an invoice into or out of it, and only AcceptSupplierInvoice
// (→ Pending Approval) or RejectSupplierInvoice (→ Rejected) end it.
const SupplierSubmittedStatus = "Submitted by Supplier"

const (
	AckAccepted = "Accepted"
	AckDeclined = "Declined"

	DeliveryNoteSubmitted = "Submitted"
	DeliveryNoteReceived  = "Received"
	DeliveryNoteWithdrawn = "Withdrawn"

	maxDeliveryNoteLines = 200
)

// poAckable: an order the supplier can still answer. Once goods are flowing
// (part received or more) the answer is moot.
var poAckable = map[string]bool{"approved": true, "ordered": true, "sent": true, "issued": true}

// poIssued: poIssuedSQL for Go.
var poIssued = map[string]bool{"approved": true, "ordered": true, "sent": true, "issued": true, "partially received": true, "received": true, "closed": true}

// poShippable: an order a supplier can ship against.
var poShippable = map[string]bool{"approved": true, "ordered": true, "sent": true, "issued": true, "partially received": true}

// poInvoiceable: an order a supplier can bill against.
var poInvoiceable = map[string]bool{"approved": true, "ordered": true, "sent": true, "issued": true, "partially received": true, "received": true}

// PortalBeingChanged is the status a supplier sees on an order it was issued
// and which is being approved again: what will change is not settled yet.
const PortalBeingChanged = "Being changed"

// poIssuedSQL: statuses an order only has once it is approved.
const poIssuedSQL = `('approved', 'ordered', 'sent', 'issued', 'partially received', 'received', 'closed')`

type portalPO struct {
	status, ackStatus, currency string
	total                       float64
}

// lockVendorPO locks the vendor's own order for a portal write.
func lockVendorPO(ctx context.Context, tx pgx.Tx, vendorID, poID string) (portalPO, error) {
	var po portalPO
	err := tx.QueryRow(ctx, `
		SELECT status, ack_status, COALESCE(currency, ''), total FROM purchase_orders
		WHERE id::text = $1 AND vendor_id::text = $2 FOR UPDATE`,
		strings.TrimSpace(poID), strings.TrimSpace(vendorID)).Scan(&po.status, &po.ackStatus, &po.currency, &po.total)
	if errors.Is(err, pgx.ErrNoRows) {
		return po, ErrNotFound
	}
	return po, err
}

func portalAudit(ctx context.Context, tx pgx.Tx, actor, action, target, detail string) error {
	if actor == "" {
		actor = "unknown"
	}
	_, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		actor, action, target, detail)
	return err
}

// AcknowledgePO records the supplier's answer to its own approved order:
// accept, or decline with a reason. The answer is final; sending the same
// answer again is a no-op, a different one is a conflict (the buyer talks to
// the supplier and re-issues or cancels the order).
func (p *Procurement) AcknowledgePO(ctx context.Context, vendorID, poID string, accept bool, note, actor string) (*PortalAnswer, error) {
	note = strings.TrimSpace(note)
	answer := AckAccepted
	if !accept {
		answer = AckDeclined
		if note == "" {
			return nil, fmt.Errorf("%w: give a reason for declining the order", ErrInvalidArgument)
		}
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	po, err := lockVendorPO(ctx, tx, vendorID, poID)
	if err != nil {
		return nil, err
	}
	if po.ackStatus == answer {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return p.portalAnswer(ctx, poID)
	}
	if po.ackStatus != "" {
		return nil, fmt.Errorf("%w: this order was already %s", ErrConflict, strings.ToLower(po.ackStatus))
	}
	if !poAckable[strings.ToLower(strings.TrimSpace(po.status))] {
		return nil, fmt.Errorf("%w: an order in status %q cannot be acknowledged", ErrConflict, po.status)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE purchase_orders SET ack_status = $2, ack_note = $3, ack_at = NOW(), ack_by = $4 WHERE id::text = $1`,
		strings.TrimSpace(poID), answer, note, actor); err != nil {
		return nil, err
	}
	detail := "supplier " + strings.ToLower(answer) + " the order"
	if note != "" {
		detail += ": " + note
	}
	if err := portalAudit(ctx, tx, actor, "acknowledge", strings.TrimSpace(poID), detail); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.portalAnswer(ctx, poID)
}

// PortalAnswer is what a supplier gets back after answering an order: the
// answer, and nothing from our side of the record (budget, request, approvers).
type PortalAnswer struct {
	ID        string `json:"id"`
	DocNo     string `json:"docNo"`
	Status    string `json:"status"`
	AckStatus string `json:"ackStatus"`
	AckNote   string `json:"ackNote"`
	AckAt     string `json:"ackAt"`
}

func (p *Procurement) portalAnswer(ctx context.Context, poID string) (*PortalAnswer, error) {
	po, err := p.GetPurchaseOrder(ctx, poID)
	if err != nil {
		return nil, err
	}
	return &PortalAnswer{ID: po.ID, DocNo: po.DocNo, Status: po.Status, AckStatus: po.AckStatus, AckNote: po.AckNote, AckAt: po.AckAt}, nil
}

// SupplierInvoiceInput is an invoice a supplier submits through the portal.
type SupplierInvoiceInput struct {
	PoID        string
	InvoiceNo   string
	Amount      float64
	VatAmount   float64
	EfrisNumber string
	Currency    string
	InvoiceDate *time.Time
	DueDate     *time.Time
	Note        string
}

// SubmitSupplierInvoice records a supplier's invoice against its own order.
// It waits as SupplierSubmittedStatus until a buyer accepts or rejects it.
// The order must be approved and not declined, the currency is the order's,
// the supplier's invoice number must be new for that supplier, and the
// amount may not take open invoices past the order total. The three-way match
// is computed for information.
func (p *Procurement) SubmitSupplierInvoice(ctx context.Context, vendorID string, in SupplierInvoiceInput, actor string) (*models.Invoice, error) {
	in.PoID = strings.TrimSpace(in.PoID)
	in.InvoiceNo = strings.TrimSpace(in.InvoiceNo)
	if in.PoID == "" || in.InvoiceNo == "" {
		return nil, fmt.Errorf("%w: poId and invoiceNo are required", ErrInvalidArgument)
	}
	if !(in.Amount > 0) || math.IsInf(in.Amount, 0) {
		return nil, fmt.Errorf("%w: amount must be greater than zero", ErrInvalidArgument)
	}
	if err := validateInvoiceTax(in.Amount, in.VatAmount, nil); err != nil {
		return nil, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	po, err := lockVendorPO(ctx, tx, vendorID, in.PoID)
	if err != nil {
		return nil, err
	}
	if po.ackStatus == AckDeclined {
		return nil, fmt.Errorf("%w: you declined this order", ErrConflict)
	}
	if !poInvoiceable[strings.ToLower(strings.TrimSpace(po.status))] {
		return nil, fmt.Errorf("%w: an order in status %q cannot be invoiced", ErrConflict, po.status)
	}
	currency := currencyOrBase(po.currency)
	if c := strings.TrimSpace(in.Currency); c != "" && currencyOrBase(c) != currency {
		return nil, fmt.Errorf("%w: invoice in the order's currency (%s)", ErrInvalidArgument, currency)
	}
	if _, _, found, err := findInvoiceNo(ctx, tx, vendorID, in.InvoiceNo, "", false); err != nil {
		return nil, err
	} else if found {
		return nil, fmt.Errorf("%w: invoice %s is already with us", ErrConflict, in.InvoiceNo)
	}
	var invoiced float64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount), 0) FROM invoices WHERE po_id::text = $1 AND lower(status) NOT IN `+invoiceClosedSQL,
		in.PoID).Scan(&invoiced); err != nil {
		return nil, err
	}
	if remaining := po.total - invoiced; in.Amount > remaining+0.005 {
		return nil, fmt.Errorf("%w: the order has %.2f %s left to invoice", ErrConflict, math.Max(remaining, 0), currency)
	}
	idate := in.InvoiceDate
	if idate == nil {
		t := time.Now().UTC()
		d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		idate = &d
	}
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO invoices (invoice_no, vendor_id, po_id, amount, currency, status, match_status, invoice_date, due_date,
		                      vat_amount, submitted_via, supplier_note, efris_number)
		VALUES ($1,$2,$3,$4,$5,$6,'',$7,$8,$9,'portal',$10,$11) RETURNING id`,
		in.InvoiceNo, strings.TrimSpace(vendorID), in.PoID, in.Amount, currency, SupplierSubmittedStatus, idate, in.DueDate,
		in.VatAmount, strings.TrimSpace(in.Note), strings.TrimSpace(in.EfrisNumber)).Scan(&id); err != nil {
		return nil, err
	}
	m, err := p.rematchInvoice(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := portalAudit(ctx, tx, actor, "submit", id,
		fmt.Sprintf("supplier invoice %s on po=%s amount=%.2f %s match=%s", in.InvoiceNo, in.PoID, in.Amount, currency, m.Status)); err != nil {
		return nil, err
	}
	out, err := scanInvoice(tx.QueryRow(ctx, `SELECT `+invoiceSelectCols+` FROM invoices WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

// AcceptSupplierInvoice takes a supplier's invoice into the normal flow
// (Pending Approval: three-way match, then ApproveInvoice).
func (p *Procurement) AcceptSupplierInvoice(ctx context.Context, id, note, actor string) (*models.Invoice, error) {
	return p.reviewSupplierInvoice(ctx, id, "Pending Approval", strings.TrimSpace(note), actor)
}

// RejectSupplierInvoice returns a supplier's invoice with a reason the
// supplier sees on the portal. It no longer claims against the order.
func (p *Procurement) RejectSupplierInvoice(ctx context.Context, id, reason, actor string) (*models.Invoice, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, fmt.Errorf("%w: give the supplier a reason", ErrInvalidArgument)
	}
	return p.reviewSupplierInvoice(ctx, id, "Rejected", reason, actor)
}

func (p *Procurement) reviewSupplierInvoice(ctx context.Context, id, next, note, actor string) (*models.Invoice, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var status string
	var poID *string
	err = tx.QueryRow(ctx, `SELECT status, po_id::text FROM invoices WHERE id::text = $1 FOR UPDATE`, id).Scan(&status, &poID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(status), SupplierSubmittedStatus) {
		return nil, fmt.Errorf("%w: invoice is %s, not waiting on a supplier review", ErrConflict, status)
	}
	if actor == "" {
		actor = "unknown"
	}
	if _, err := tx.Exec(ctx, `
		UPDATE invoices SET status = $2, review_note = $3, reviewed_by = $4, reviewed_at = NOW() WHERE id::text = $1`,
		id, next, note, actor); err != nil {
		return nil, err
	}
	action := "accept"
	if next == "Rejected" {
		action = "reject"
	}
	if err := portalAudit(ctx, tx, actor, action, id, "supplier invoice "+strings.ToLower(next)+" "+note); err != nil {
		return nil, err
	}
	if next != "Rejected" {
		if _, err := p.rematchInvoice(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	msg := MsgInvoiceAccept
	if next == "Rejected" {
		msg = MsgInvoiceReturn
	}
	if err := p.queueInvoiceMessage(ctx, tx, id, msg, note, actor); err != nil {
		return nil, err
	}
	out, err := scanInvoice(tx.QueryRow(ctx, `SELECT `+invoiceSelectCols+` FROM invoices WHERE id::text = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeliveryNoteLineInput is one shipped line.
type DeliveryNoteLineInput struct {
	ItemID string  `json:"itemId"`
	Qty    float64 `json:"qty"`
}

// DeliveryNoteInput is what a supplier says it shipped against an order.
type DeliveryNoteInput struct {
	SupplierRef string
	ShipDate    *time.Time
	Carrier     string
	Tracking    string
	Notes       string
	Lines       []DeliveryNoteLineInput
}

// SubmitDeliveryNote records a shipment against the supplier's own order.
// Every item must be on the order, and per item the quantity may not exceed
// what is still open: ordered, less received, less what other submitted
// notes already have on the way.
func (p *Procurement) SubmitDeliveryNote(ctx context.Context, vendorID, poID string, in DeliveryNoteInput, actor string) (*models.DeliveryNote, error) {
	poID = strings.TrimSpace(poID)
	if len(in.Lines) == 0 {
		return nil, fmt.Errorf("%w: a delivery note needs at least one line", ErrInvalidArgument)
	}
	if len(in.Lines) > maxDeliveryNoteLines {
		return nil, fmt.Errorf("%w: at most %d lines", ErrInvalidArgument, maxDeliveryNoteLines)
	}
	want := map[string]float64{}
	for i := range in.Lines {
		l := &in.Lines[i]
		l.ItemID = strings.TrimSpace(l.ItemID)
		if l.ItemID == "" || !(l.Qty > 0) || math.IsInf(l.Qty, 0) {
			return nil, fmt.Errorf("%w: line %d needs an itemId and a quantity above zero", ErrInvalidArgument, i+1)
		}
		want[l.ItemID] += l.Qty
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	po, err := lockVendorPO(ctx, tx, vendorID, poID)
	if err != nil {
		return nil, err
	}
	if po.ackStatus == AckDeclined {
		return nil, fmt.Errorf("%w: you declined this order", ErrConflict)
	}
	if !poShippable[strings.ToLower(strings.TrimSpace(po.status))] {
		return nil, fmt.Errorf("%w: nothing can ship against an order in status %q", ErrConflict, po.status)
	}
	rows, err := tx.Query(ctx, `
		SELECT pl.item_id::text, SUM(pl.qty) - SUM(pl.closed_qty) - SUM(pl.received_qty)
		       - COALESCE((SELECT SUM(dl.qty) FROM delivery_note_lines dl JOIN delivery_notes dn ON dn.id = dl.delivery_note_id
		                   WHERE dn.po_id = pl.po_id AND dn.status = 'Submitted' AND dl.item_id = pl.item_id), 0)
		FROM po_lines pl WHERE pl.po_id::text = $1 AND pl.item_id IS NOT NULL GROUP BY pl.po_id, pl.item_id`, poID)
	if err != nil {
		return nil, err
	}
	open := map[string]float64{}
	for rows.Next() {
		var item string
		var q float64
		if err := rows.Scan(&item, &q); err != nil {
			rows.Close()
			return nil, err
		}
		open[item] = q
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for item, q := range want {
		left, ok := open[item]
		if !ok {
			return nil, fmt.Errorf("%w: item %s is not on this order", ErrInvalidArgument, item)
		}
		if q > left+1e-9 {
			return nil, fmt.Errorf("%w: item %s has %g left to ship", ErrConflict, item, math.Max(left, 0))
		}
	}
	ship := in.ShipDate
	if ship == nil {
		t := time.Now().UTC()
		d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		ship = &d
	}
	dnNo, err := nextSeqNo(ctx, tx, deliveryNoteSeries, "DN")
	if err != nil {
		return nil, err
	}
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO delivery_notes (doc_no, vendor_id, po_id, supplier_ref, ship_date, carrier, tracking, notes, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id::text`,
		dnNo, strings.TrimSpace(vendorID), poID, strings.TrimSpace(in.SupplierRef), ship,
		strings.TrimSpace(in.Carrier), strings.TrimSpace(in.Tracking), strings.TrimSpace(in.Notes), actor).Scan(&id); err != nil {
		return nil, err
	}
	for i, l := range in.Lines {
		if _, err := tx.Exec(ctx, `INSERT INTO delivery_note_lines (delivery_note_id, line_no, item_id, qty) VALUES ($1,$2,$3,$4)`,
			id, i+1, l.ItemID, l.Qty); err != nil {
			return nil, err
		}
	}
	if err := portalAudit(ctx, tx, actor, "create", id, fmt.Sprintf("delivery note on po=%s, %d lines", poID, len(in.Lines))); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.getDeliveryNote(ctx, id)
}

// WithdrawDeliveryNote takes back a note nobody has received yet.
func (p *Procurement) WithdrawDeliveryNote(ctx context.Context, vendorID, id, actor string) (*models.DeliveryNote, error) {
	tag, err := p.pool.Exec(ctx, `
		UPDATE delivery_notes SET status = 'Withdrawn' WHERE id::text = $1 AND vendor_id::text = $2 AND status = 'Submitted'`,
		strings.TrimSpace(id), strings.TrimSpace(vendorID))
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		dn, err := p.getDeliveryNote(ctx, id)
		if err != nil || dn.VendorID != strings.TrimSpace(vendorID) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: delivery note is %s", ErrConflict, strings.ToLower(dn.Status))
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'withdraw',$2,'delivery note withdrawn')`,
		actor, strings.TrimSpace(id)); err != nil {
		return nil, err
	}
	return p.getDeliveryNote(ctx, id)
}

// DeliveryNoteFilter narrows ListDeliveryNotes. VendorID is set for portal
// callers; PoID and Status are optional.
type DeliveryNoteFilter struct {
	VendorID, PoID, Status string
	Limit, Offset          int
}

// ListDeliveryNotes returns delivery notes, newest first, with their lines.
func (p *Procurement) ListDeliveryNotes(ctx context.Context, f DeliveryNoteFilter) ([]models.DeliveryNote, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	return p.queryDeliveryNotes(ctx, `
		WHERE ($1 = '' OR dn.vendor_id::text = $1) AND ($2 = '' OR dn.po_id::text = $2) AND ($3 = '' OR dn.status = $3)
		ORDER BY dn.created_at DESC, dn.id LIMIT $4 OFFSET $5`,
		strings.TrimSpace(f.VendorID), strings.TrimSpace(f.PoID), strings.TrimSpace(f.Status), f.Limit, f.Offset)
}

func (p *Procurement) getDeliveryNote(ctx context.Context, id string) (*models.DeliveryNote, error) {
	out, err := p.queryDeliveryNotes(ctx, `WHERE dn.id::text = $1`, strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return &out[0], nil
}

func (p *Procurement) queryDeliveryNotes(ctx context.Context, where string, args ...any) ([]models.DeliveryNote, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT dn.id::text, dn.doc_no, dn.vendor_id::text, COALESCE(v.name, ''), dn.po_id::text, COALESCE(po.doc_no, ''),
		       dn.supplier_ref, dn.ship_date, dn.carrier, dn.tracking, dn.notes, dn.status, dn.grn_id::text, dn.created_at
		FROM delivery_notes dn
		LEFT JOIN vendors v ON v.id = dn.vendor_id
		LEFT JOIN purchase_orders po ON po.id = dn.po_id
		`+where, args...)
	if err != nil {
		return nil, err
	}
	out := []models.DeliveryNote{}
	idx := map[string]int{}
	ids := []string{}
	for rows.Next() {
		var dn models.DeliveryNote
		var ship time.Time
		var created time.Time
		if err := rows.Scan(&dn.ID, &dn.DocNo, &dn.VendorID, &dn.VendorName, &dn.PoID, &dn.PoDocNo,
			&dn.SupplierRef, &ship, &dn.Carrier, &dn.Tracking, &dn.Notes, &dn.Status, &dn.GrnID, &created); err != nil {
			rows.Close()
			return nil, err
		}
		dn.ShipDate = ship.UTC().Format("2006-01-02")
		dn.CreatedAt = created.UTC().Format(time.RFC3339)
		dn.Lines = []models.DeliveryNoteLine{}
		idx[dn.ID] = len(out)
		ids = append(ids, dn.ID)
		out = append(out, dn)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	lrows, err := p.pool.Query(ctx, `
		SELECT dl.delivery_note_id::text, dl.line_no, dl.item_id::text, COALESCE(i.name, ''), dl.qty
		FROM delivery_note_lines dl LEFT JOIN items i ON i.id = dl.item_id
		WHERE dl.delivery_note_id::text = ANY($1) ORDER BY dl.delivery_note_id, dl.line_no`, ids)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var noteID string
		var l models.DeliveryNoteLine
		if err := lrows.Scan(&noteID, &l.LineNo, &l.ItemID, &l.ItemName, &l.Qty); err != nil {
			return nil, err
		}
		out[idx[noteID]].Lines = append(out[idx[noteID]].Lines, l)
	}
	return out, lrows.Err()
}

// GrnExtras are optional CreateGrn inputs.
type GrnExtras struct {
	// DeliveryNoteID receives a supplier's delivery note: it must be
	// Submitted, from the receipt's vendor, on the receipt's order. It becomes
	// Received and points at the receipt.
	DeliveryNoteID string
}

// receiveDeliveryNote links a delivery note to the receipt being created.
func receiveDeliveryNote(ctx context.Context, tx pgx.Tx, noteID, grnID, vendorID string, poID *string) error {
	noteID = strings.TrimSpace(noteID)
	if noteID == "" {
		return nil
	}
	if poID == nil || strings.TrimSpace(*poID) == "" {
		return fmt.Errorf("%w: a receipt from a delivery note needs the note's poId", ErrInvalidArgument)
	}
	var status, noteVendor, notePO string
	err := tx.QueryRow(ctx, `SELECT status, vendor_id::text, po_id::text FROM delivery_notes WHERE id::text = $1 FOR UPDATE`, noteID).
		Scan(&status, &noteVendor, &notePO)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: delivery note %s not found", ErrInvalidArgument, noteID)
	}
	if err != nil {
		return err
	}
	if status != DeliveryNoteSubmitted {
		return fmt.Errorf("%w: delivery note is %s", ErrConflict, strings.ToLower(status))
	}
	if noteVendor != strings.TrimSpace(vendorID) || notePO != strings.TrimSpace(*poID) {
		return fmt.Errorf("%w: the delivery note is for another vendor or order", ErrInvalidArgument)
	}
	_, err = tx.Exec(ctx, `UPDATE delivery_notes SET status = 'Received', grn_id = $2 WHERE id::text = $1`, noteID, grnID)
	return err
}

// deliveryNoteGrnLines are a delivery note's lines on the order's lines, for a
// receipt that takes the note as shipped. A note names items, not order lines:
// an item ordered on two lines fills the first, then the next. Anything past
// what is open stays on the last, for the receipt limit to judge.
func (p *Procurement) deliveryNoteGrnLines(ctx context.Context, tx pgx.Tx, noteID, poID string) ([]models.GrnLine, error) {
	order, err := p.poReceiptLines(ctx, tx, strings.TrimSpace(poID))
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT item_id::text, qty FROM delivery_note_lines WHERE delivery_note_id::text = $1 ORDER BY line_no`,
		strings.TrimSpace(noteID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.GrnLine{}
	for rows.Next() {
		var item string
		var qty decimal.Decimal
		if err := rows.Scan(&item, &qty); err != nil {
			return nil, err
		}
		var on []int
		for i, o := range order {
			if o.item == item {
				on = append(on, i)
			}
		}
		if len(on) == 0 {
			out = append(out, models.GrnLine{ItemID: item, Qty: qty.InexactFloat64()})
			continue
		}
		for n, i := range on {
			take := decimal.Min(qty, decimal.Max(order[i].open(), decimal.Zero))
			if n == len(on)-1 {
				take = qty
			}
			if !take.IsPositive() {
				continue
			}
			id := order[i].id
			out = append(out, models.GrnLine{PoLineID: &id, ItemID: item, Qty: take.InexactFloat64(), UnitPrice: order[i].price.InexactFloat64()})
			order[i].received = order[i].received.Add(take)
			qty = qty.Sub(take)
		}
	}
	return out, rows.Err()
}

// PortalOwnsRecord reports whether a record an attachment hangs off belongs
// to the vendor. ownerRef is the record's id. Kinds: invoice, delivery_note,
// quote.
func (p *Procurement) PortalOwnsRecord(ctx context.Context, vendorID, ownerType, ownerRef string) (bool, error) {
	var table string
	switch strings.TrimSpace(ownerType) {
	case "invoice":
		table = "invoices"
	case "delivery_note":
		table = "delivery_notes"
	case "quote":
		table = "rfq_quotes"
	default:
		return false, fmt.Errorf("%w: ownerType must be invoice, delivery_note or quote", ErrInvalidArgument)
	}
	var ok bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id::text = $1 AND vendor_id::text = $2)`,
		strings.TrimSpace(ownerRef), strings.TrimSpace(vendorID)).Scan(&ok)
	return ok, err
}

// PortalPage is a page of a portal list.
type PortalPage struct {
	Limit, Offset int
}

func (pg PortalPage) norm() PortalPage {
	if pg.Limit <= 0 || pg.Limit > 200 {
		pg.Limit = 50
	}
	if pg.Offset < 0 {
		pg.Offset = 0
	}
	return pg
}

// PortalPO is an order as its supplier sees it.
type PortalPO struct {
	ID            string  `json:"id"`
	DocNo         string  `json:"docNo"`
	Title         string  `json:"title"`
	Total         float64 `json:"total"`
	Currency      string  `json:"currency"`
	Status        string  `json:"status"`
	PaymentStatus string  `json:"paymentStatus"`
	CreatedAt     string  `json:"createdAt"`
	ExpectedDate  string  `json:"expectedDate"`
	AckStatus     string  `json:"ackStatus"`
	AckNote       string  `json:"ackNote"`
	AckAt         string  `json:"ackAt,omitempty"`
	// Invoiced is what open and booked invoices already claim; the rest is
	// what the supplier may still bill.
	Invoiced float64        `json:"invoiced"`
	Lines    []PortalPOLine `json:"lines"`
}

// PortalPOLine is an order line with what is left to ship.
type PortalPOLine struct {
	ItemID      string  `json:"itemId"`
	ItemName    string  `json:"itemName"`
	Qty         float64 `json:"qty"`
	ReceivedQty float64 `json:"receivedQty"`
	InTransit   float64 `json:"inTransit"`
	UnitPrice   float64 `json:"unitPrice"`
}

// ListPortalPOs pages the vendor's orders, newest first, with lines. It
// returns one more row than asked for so the caller can say hasMore.
func (p *Procurement) ListPortalPOs(ctx context.Context, vendorID string, pg PortalPage) ([]PortalPO, error) {
	pg = pg.norm()
	// Only orders issued to this supplier: never a draft, nor one waiting for
	// its first approval. A changed order says so and nothing more until it is
	// approved again.
	rows, err := p.pool.Query(ctx, `
		SELECT po.id::text, COALESCE(po.doc_no, ''), po.title, po.total, po.currency, po.status, po.payment_status,
		       COALESCE(po.created_at::text, ''), COALESCE(po.expected_date::text, ''), po.ack_status, po.ack_note, po.ack_at,
		       COALESCE((SELECT SUM(i.amount) FROM invoices i WHERE i.po_id = po.id AND lower(i.status) NOT IN `+invoiceClosedSQL+`), 0)
		FROM purchase_orders po WHERE po.vendor_id::text = $1
		  AND (lower(btrim(po.status)) IN `+poIssuedSQL+` OR po.issued_vendor_id = po.vendor_id)
		ORDER BY po.created_at DESC, po.id LIMIT $2 OFFSET $3`, strings.TrimSpace(vendorID), pg.Limit+1, pg.Offset)
	if err != nil {
		return nil, err
	}
	out := []PortalPO{}
	idx := map[string]int{}
	ids := []string{}
	for rows.Next() {
		var o PortalPO
		var ackAt *time.Time
		if err := rows.Scan(&o.ID, &o.DocNo, &o.Title, &o.Total, &o.Currency, &o.Status, &o.PaymentStatus,
			&o.CreatedAt, &o.ExpectedDate, &o.AckStatus, &o.AckNote, &ackAt, &o.Invoiced); err != nil {
			rows.Close()
			return nil, err
		}
		if ackAt != nil {
			o.AckAt = ackAt.UTC().Format(time.RFC3339)
		}
		o.Lines = []PortalPOLine{}
		if st := strings.ToLower(strings.TrimSpace(o.Status)); !poIssued[st] && st != "cancelled" {
			o = PortalPO{ID: o.ID, DocNo: o.DocNo, Currency: o.Currency, Status: PortalBeingChanged, PaymentStatus: o.PaymentStatus,
				CreatedAt: o.CreatedAt, AckStatus: o.AckStatus, AckNote: o.AckNote, AckAt: o.AckAt, Invoiced: o.Invoiced, Lines: o.Lines}
			out = append(out, o)
			continue
		}
		idx[o.ID] = len(out)
		ids = append(ids, o.ID)
		out = append(out, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	lrows, err := p.pool.Query(ctx, `
		SELECT pl.po_id::text, COALESCE(pl.item_id::text, ''), COALESCE(i.name, pl.description), pl.qty, pl.received_qty, pl.unit_price,
		       COALESCE((SELECT SUM(dl.qty) FROM delivery_note_lines dl JOIN delivery_notes dn ON dn.id = dl.delivery_note_id
		                 WHERE dn.po_id = pl.po_id AND dn.status = 'Submitted' AND dl.item_id = pl.item_id), 0)
		FROM po_lines pl LEFT JOIN items i ON i.id = pl.item_id
		WHERE pl.po_id::text = ANY($1) ORDER BY pl.po_id, i.name`, ids)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var poID string
		var l PortalPOLine
		if err := lrows.Scan(&poID, &l.ItemID, &l.ItemName, &l.Qty, &l.ReceivedQty, &l.UnitPrice, &l.InTransit); err != nil {
			return nil, err
		}
		out[idx[poID]].Lines = append(out[idx[poID]].Lines, l)
	}
	return out, lrows.Err()
}

// PortalInvoice is an invoice as its supplier sees it.
type PortalInvoice struct {
	ID            string  `json:"id"`
	DocNo         string  `json:"docNo"`
	InvoiceNo     string  `json:"invoiceNo"`
	Amount        float64 `json:"amount"`
	Total         float64 `json:"total"`
	VatAmount     float64 `json:"vatAmount"`
	AmountPaid    float64 `json:"amountPaid"`
	Balance       float64 `json:"balance"`
	Currency      string  `json:"currency"`
	Status        string  `json:"status"`
	PaymentStatus string  `json:"paymentStatus"`
	MatchStatus   string  `json:"matchStatus"`
	InvoiceDate   string  `json:"invoiceDate"`
	DueDate       string  `json:"dueDate"`
	PoID          string  `json:"poId"`
	PoDocNo       string  `json:"poDocNo"`
	SubmittedVia  string  `json:"submittedVia"`
	SupplierNote  string  `json:"supplierNote"`
	ReviewNote    string  `json:"reviewNote"`
}

// ListPortalInvoices pages the vendor's invoices, newest first, one extra row
// for hasMore. paymentStatus reads Unpaid / Part paid / Paid off the amount
// paid, for invoices finance has booked; others carry their review state.
func (p *Procurement) ListPortalInvoices(ctx context.Context, vendorID string, pg PortalPage) ([]PortalInvoice, error) {
	pg = pg.norm()
	rows, err := p.pool.Query(ctx, `
		SELECT i.id::text, COALESCE(i.invoice_no, ''), i.amount, i.vat_amount, i.amount_paid, i.currency, i.status, i.match_status,
		       COALESCE(i.invoice_date::text, ''), COALESCE(i.due_date::text, ''), COALESCE(i.po_id::text, ''), COALESCE(po.doc_no, ''),
		       i.submitted_via, i.supplier_note, i.review_note
		FROM invoices i LEFT JOIN purchase_orders po ON po.id = i.po_id
		WHERE i.vendor_id::text = $1 ORDER BY i.invoice_date DESC NULLS LAST, i.id LIMIT $2 OFFSET $3`,
		strings.TrimSpace(vendorID), pg.Limit+1, pg.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PortalInvoice{}
	for rows.Next() {
		var i PortalInvoice
		if err := rows.Scan(&i.ID, &i.InvoiceNo, &i.Amount, &i.VatAmount, &i.AmountPaid, &i.Currency, &i.Status, &i.MatchStatus,
			&i.InvoiceDate, &i.DueDate, &i.PoID, &i.PoDocNo, &i.SubmittedVia, &i.SupplierNote, &i.ReviewNote); err != nil {
			return nil, err
		}
		i.DocNo, i.Total = i.InvoiceNo, i.Amount
		i.Balance = math.Round((i.Amount-i.AmountPaid)*100) / 100
		i.PaymentStatus = portalPaymentStatus(i.Status, i.Amount, i.AmountPaid)
		out = append(out, i)
	}
	return out, rows.Err()
}

func portalPaymentStatus(status string, amount, paid float64) string {
	if !invoiceBooked(status) {
		return ""
	}
	switch {
	case paid <= 0:
		return "Unpaid"
	case paid+0.005 < amount:
		return "Part paid"
	}
	return "Paid"
}
