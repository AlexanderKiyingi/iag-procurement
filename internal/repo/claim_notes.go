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

// Claim notes (plan 2.4, migration 060). When goods were returned that a booked
// invoice already billed, we ask the supplier to credit the invoice. Finance
// books it as an AP credit note: in finance's books a credit note LOWERS what we
// owe (what buyers call a "debit note" is finance's credit note). The claim's own
// number is the reference finance books it under, so a retry cannot book it twice.

const claimNotesDocNoKey = "claim_notes_doc_no_key"

// ClaimNote is a claim on one invoice.
type ClaimNote struct {
	ID          string  `json:"id"`
	DocNo       string  `json:"docNo"`
	ReturnID    string  `json:"returnId"`
	ReturnDocNo string  `json:"returnDocNo"`
	InvoiceID   string  `json:"invoiceId"`
	InvoiceNo   string  `json:"invoiceNo"`
	VendorID    string  `json:"vendorId"`
	PoID        *string `json:"poId"`
	NetAmount   float64 `json:"netAmount"`
	Amount      float64 `json:"amount"`
	Quantity    float64 `json:"quantity"`
	Currency    string  `json:"currency"`
	Reason      string  `json:"reason"`
	CreatedBy   string  `json:"createdBy"`
	CreatedAt   string  `json:"createdAt"`
}

const claimNoteCols = `c.id::text, COALESCE(c.doc_no, ''), c.return_id::text, COALESCE(r.doc_no, ''), c.invoice_id::text,
	COALESCE(i.invoice_no, ''), c.vendor_id::text, c.po_id::text, c.net_amount, c.amount, c.quantity, c.currency, c.reason,
	c.created_by, c.created_at`

func loadClaimNotes(ctx context.Context, q querier, where string, args ...any) ([]ClaimNote, error) {
	rows, err := q.Query(ctx, `
		SELECT `+claimNoteCols+` FROM claim_notes c
		JOIN supplier_returns r ON r.id = c.return_id JOIN invoices i ON i.id = c.invoice_id
		WHERE `+where+` ORDER BY c.created_at, c.id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (c ClaimNote, err error) {
		var at time.Time
		if err = r.Scan(&c.ID, &c.DocNo, &c.ReturnID, &c.ReturnDocNo, &c.InvoiceID, &c.InvoiceNo, &c.VendorID, &c.PoID,
			&c.NetAmount, &c.Amount, &c.Quantity, &c.Currency, &c.Reason, &c.CreatedBy, &at); err == nil {
			c.CreatedAt = at.UTC().Format(time.RFC3339)
		}
		return
	})
}

// ListClaimNotes lists claim notes, newest first; invoiceID and vendorID may be blank.
func (p *Procurement) ListClaimNotes(ctx context.Context, invoiceID, vendorID string) ([]ClaimNote, error) {
	out, err := loadClaimNotes(ctx, p.pool, `($1 = '' OR c.invoice_id::text = $1) AND ($2 = '' OR c.vendor_id::text = $2)`,
		strings.ToLower(strings.TrimSpace(invoiceID)), strings.ToLower(strings.TrimSpace(vendorID)))
	if out == nil {
		out = []ClaimNote{}
	}
	return out, err
}

// RaiseClaimNotes raises the claim notes a Sent or Settled return still needs,
// for when an invoice was booked after the return went. Nothing is raised twice.
func (p *Procurement) RaiseClaimNotes(ctx context.Context, returnID, actor string) (*SupplierReturn, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	r, err := lockReturn(ctx, tx, returnID)
	if err != nil {
		return nil, err
	}
	if r.Status != ReturnSent && r.Status != ReturnSettled {
		return nil, fmt.Errorf("%w: return %s has not been sent, so the supplier has nothing to credit", ErrConflict, r.DocNo)
	}
	if r.Lines, err = loadReturnLines(ctx, tx, r.ID); err != nil {
		return nil, err
	}
	if _, err := p.raiseClaimNotesTx(ctx, tx, &r, actor); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetSupplierReturn(ctx, r.ID)
}

// raiseClaimNotesTx asks the supplier to credit invoices that billed more than
// is now net received. The receipt is locked by the caller; this locks the
// invoices it touches. Returns the notes raised.
//
// What can be claimed: the returned value not yet claimed for this return, and
// no more than the booked invoices on the order bill above the value now
// received net of returns. Spread over invoices newest first, each limited to
// what it billed and has not already had credited.
func (p *Procurement) raiseClaimNotesTx(ctx context.Context, tx pgx.Tx, r *SupplierReturn, actor string) ([]ClaimNote, error) {
	poID := deref(r.PoID)
	if poID == "" {
		return nil, nil
	}
	var returnValue, returnQty, claimedValue decimal.Decimal
	for _, l := range r.Lines {
		returnValue = returnValue.Add(decimal.NewFromFloat(l.Qty).Mul(decimal.NewFromFloat(l.UnitPrice)))
		returnQty = returnQty.Add(decimal.NewFromFloat(l.Qty))
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(net_amount), 0) FROM claim_notes WHERE return_id::text = $1`, r.ID).Scan(&claimedValue); err != nil {
		return nil, err
	}
	want := returnValue.Sub(claimedValue)
	if !want.IsPositive() {
		return nil, nil
	}

	// Newest booked invoices of this supplier on the order first.
	rows, err := tx.Query(ctx, `
		SELECT id::text, COALESCE(NULLIF(invoice_no, ''), id::text), amount - vat_amount, vat_amount
		FROM invoices
		WHERE po_id::text = $1 AND vendor_id::text = $2 AND lower(status) IN `+invoiceBookedSQL+`
		ORDER BY approved_at DESC NULLS LAST, id DESC
		FOR UPDATE`, poID, r.VendorID)
	if err != nil {
		return nil, err
	}
	type inv struct {
		id, no   string
		net, vat decimal.Decimal
		credited decimal.Decimal
	}
	invoices, err := pgx.CollectRows(rows, func(x pgx.CollectableRow) (i inv, err error) {
		err = x.Scan(&i.id, &i.no, &i.net, &i.vat)
		return
	})
	if err != nil {
		return nil, err
	}
	if len(invoices) == 0 {
		return nil, nil
	}
	var billed, credited decimal.Decimal
	for i := range invoices {
		if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(net_amount), 0) FROM claim_notes WHERE invoice_id::text = $1`, invoices[i].id).Scan(&invoices[i].credited); err != nil {
			return nil, err
		}
		billed = billed.Add(invoices[i].net)
		credited = credited.Add(invoices[i].credited)
	}
	received, err := netReceivedValue(ctx, tx, poID)
	if err != nil {
		return nil, err
	}
	excess := billed.Sub(credited).Sub(received)
	left := decimal.Min(want, excess)
	if !left.IsPositive() {
		return nil, nil
	}

	var partyID string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(party_id::text, '') FROM vendors WHERE id::text = $1`, r.VendorID).Scan(&partyID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var notes []ClaimNote
	for _, in := range invoices {
		if !left.IsPositive() {
			break
		}
		cap := in.net.Sub(in.credited)
		if !cap.IsPositive() {
			continue
		}
		net := decimal.Min(left, cap)
		vat := decimal.Zero
		if in.net.IsPositive() {
			vat = net.Mul(in.vat).Div(in.net).Round(2)
		}
		gross := net.Add(vat)
		qty := decimal.Zero
		if returnValue.IsPositive() {
			qty = returnQty.Mul(net).Div(returnValue).Round(3)
		}
		var id string
		docNo, err := insertWithPlainDocNo(ctx, tx, "CLM", claimNotesDocNoKey, func(q pgx.Tx, docNo string) error {
			return q.QueryRow(ctx, `
				INSERT INTO claim_notes (doc_no, return_id, invoice_id, vendor_id, po_id, net_amount, amount, quantity, currency, reason, created_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id::text`,
				docNo, r.ID, in.id, r.VendorID, poID, net, gross, qty, r.Currency,
				"Goods returned on "+r.DocNo, strings.TrimSpace(actor)).Scan(&id)
		})
		if err != nil {
			return nil, err
		}
		if p.outbox != nil {
			key, payload, err := events.BuildClaimNoteRaised(events.ClaimNoteRaised{
				ClaimRef: docNo, ReturnNo: r.DocNo, InvoiceRef: in.no, VendorRef: r.VendorID, PartyID: partyID, PoRef: poID,
				Amount: gross.StringFixed(2), Currency: r.Currency, Quantity: strconv.FormatFloat(mustFloat(qty), 'f', -1, 64),
				Reason: "Goods returned on " + r.DocNo,
			})
			if err != nil {
				return nil, err
			}
			if err := p.outbox.EnqueueTx(ctx, tx, events.TypeClaimNoteRaised, key, payload); err != nil {
				return nil, err
			}
		}
		if err := p.auditTx(ctx, tx, actor, "create", id, fmt.Sprintf("claim note %s on invoice %s for %s %s", docNo, in.no, r.Currency, gross.StringFixed(2))); err != nil {
			return nil, err
		}
		notes = append(notes, ClaimNote{ID: id, DocNo: docNo, ReturnID: r.ID, InvoiceID: in.id, InvoiceNo: in.no,
			NetAmount: mustFloat(net), Amount: mustFloat(gross), Currency: r.Currency})
		left = left.Sub(net)
	}
	return notes, nil
}

func mustFloat(d decimal.Decimal) float64 {
	f, _ := d.Float64()
	return f
}

// netReceivedValue is what an order has received, less what went back: the
// recognised value of each posted receipt (or its line value when never
// recognised), minus sent returns at their lines' value. Never below zero.
func netReceivedValue(ctx context.Context, q querier, poID string) (decimal.Decimal, error) {
	var v decimal.Decimal
	err := q.QueryRow(ctx, `
		SELECT GREATEST(COALESCE(SUM(CASE WHEN g.budget_recognized THEN g.recognized_amount
		                         ELSE (SELECT COALESCE(SUM(gl.qty * gl.unit_price), 0) FROM grn_lines gl WHERE gl.grn_id = g.id) END), 0)
		       - `+sentReturnValueSQL+`, 0)
		FROM grns g WHERE g.po_id::text = $1 AND lower(g.status) IN ('posted','received')`, poID).Scan(&v)
	return v, err
}

// sentReturnValueSQL is the value of goods sent back on the order $1.
const sentReturnValueSQL = `(SELECT COALESCE(SUM(rl.qty * rl.unit_price), 0)
	FROM supplier_return_lines rl JOIN supplier_returns r ON r.id = rl.return_id
	WHERE r.po_id::text = $1 AND r.status IN ('Sent', 'Settled'))`
