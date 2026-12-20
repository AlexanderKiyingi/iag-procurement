package repo

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// VendorPayment is one settlement finance executed (finance.payment.made).
type VendorPayment struct {
	// DocumentRef is the finance AP item's document_ref: the invoice number
	// procurement sent as documentRef on procurement.invoice.received (or the
	// invoice id when it had no number).
	DocumentRef string
	// VendorRef is the procurement vendor id sent as vendorRef on
	// invoice.received; PartyID is the shared party key. Either narrows the
	// match; both blank (older finance builds) matches on DocumentRef alone.
	VendorRef string
	PartyID   string
	// PaymentRef is finance's payment reference; it keys idempotency.
	PaymentRef string
	Amount     float64
	Currency   string
	Method     string
	PayDate    *time.Time
}

// RecordVendorPayment reflects a settlement that finance already executed back
// into procurement's read model: it inserts a payments row, adds the amount to
// the invoice's amount_paid, and marks the invoice "Paid" only once the
// cumulative amount covers it ("Part paid" until then). A fully paid invoice
// flips the linked PO's payment_status to "Issued".
//
// The invoice is matched on (invoice number or id = DocumentRef) and, when
// finance names one, the vendor (VendorRef = vendor id, or PartyID = the
// vendor's party key). Invoice numbers are the supplier's and are not unique
// across suppliers, so an ambiguous match (more than one invoice) is refused —
// logged and treated as handled — rather than settling an arbitrary one, which
// the old `id OR invoice_no … LIMIT 1` did.
//
// Idempotent two ways: the caller dedupes on the platform event id, and the
// paymentRef unique index makes a duplicate insert a no-op. Unknown refs (a
// settlement for a non-procurement AP item) are ignored, not errored. A
// non-positive amount (finance builds that sent none) is treated as settling
// the outstanding balance, preserving the old "mark Paid" behaviour.
func (p *Procurement) RecordVendorPayment(ctx context.Context, in VendorPayment) error {
	ref := strings.TrimSpace(in.DocumentRef)
	if ref == "" {
		return nil
	}
	vendorRef := strings.TrimSpace(in.VendorRef)
	partyID := strings.TrimSpace(in.PartyID)
	method := in.Method
	if method == "" {
		method = "Bank Transfer"
	}
	payDate := in.PayDate
	if payDate == nil {
		t := time.Now().UTC()
		d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		payDate = &d
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	type match struct {
		id, vendorID, currency, status string
		poID                           *string
		amount, paid                   float64
	}
	rows, err := tx.Query(ctx, `
		SELECT i.id::text, i.vendor_id::text, i.po_id::text, i.currency, i.status, i.amount, i.amount_paid
		FROM invoices i
		LEFT JOIN vendors v ON v.id = i.vendor_id
		WHERE (i.invoice_no = $1 OR i.id::text = $1)
		  AND (($2 = '' AND $3 = '')
		       OR ($2 <> '' AND i.vendor_id::text = $2)
		       OR ($3 <> '' AND v.party_id::text = $3))
		FOR UPDATE OF i`, ref, vendorRef, partyID)
	if err != nil {
		return err
	}
	var matches []match
	for rows.Next() {
		var m match
		if err := rows.Scan(&m.id, &m.vendorID, &m.poID, &m.currency, &m.status, &m.amount, &m.paid); err != nil {
			rows.Close()
			return err
		}
		matches = append(matches, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	switch len(matches) {
	case 0:
		return nil // not a procurement invoice — nothing to reconcile
	case 1:
	default:
		log.Printf("procurement: payment %s for documentRef=%q vendorRef=%q partyId=%q matches %d invoices; not applied",
			in.PaymentRef, ref, vendorRef, partyID, len(matches))
		return nil
	}
	inv := matches[0]

	amount := in.Amount
	if amount <= 0 {
		amount = inv.amount - inv.paid
		if amount < 0 {
			amount = 0
		}
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = currencyOrBase(inv.currency)
	}

	// payments.reference is the human-facing key and carries the finance
	// payment ref; the row key is the column's own gen_random_uuid().
	const insertPayment = `
		INSERT INTO payments (invoice_id, vendor_id, amount, currency, pay_date, method, reference, status, initiated_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'Cleared','finance')`
	paymentRef := strings.TrimSpace(in.PaymentRef)
	if paymentRef == "" {
		// A generated reference that clashes is a coincidence, not a replay:
		// mint another rather than let ON CONFLICT drop the payment.
		paymentRef, err = insertWithPlainDocNo(ctx, tx, "PMT", paymentsReferenceKey, func(q pgx.Tx, ref string) error {
			_, err := q.Exec(ctx, insertPayment, inv.id, inv.vendorID, amount, currency, payDate, method, ref)
			return err
		})
		if err != nil {
			return err
		}
	} else {
		tag, err := tx.Exec(ctx, insertPayment+`
		ON CONFLICT (reference) WHERE reference <> '' DO NOTHING`,
			inv.id, inv.vendorID, amount, currency, payDate, method, paymentRef,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil // already recorded this payment ref
		}
	}
	// The procurement status does not gate the writeback: finance has already
	// paid. A payment against an invoice procurement never approved is
	// recorded the same way, and logged.
	logIfUnapprovedPayment(inv.id, inv.status, paymentRef)

	paid := inv.paid + amount
	status := "Part paid"
	if paid+0.005 >= inv.amount {
		status = "Paid"
	}
	if _, err := tx.Exec(ctx, `
		UPDATE invoices SET amount_paid = $2, status = $3, payment_date = $4, payment_method = $5 WHERE id = $1`,
		inv.id, paid, status, payDate, method,
	); err != nil {
		return err
	}
	if status == "Paid" && inv.poID != nil && strings.TrimSpace(*inv.poID) != "" {
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET payment_status = 'Issued' WHERE id = $1`, *inv.poID); err != nil {
			return err
		}
	}
	if status == "Paid" {
		if err := p.queueInvoiceMessage(ctx, tx, inv.id, MsgInvoicePaid, "", "finance"); err != nil {
			return err
		}
	}
	if err := p.auditTx(ctx, tx, "finance", "payment", inv.id,
		fmt.Sprintf("vendor payment %s of %.2f %s settled in finance (paid %.2f of %.2f: %s)",
			paymentRef, amount, currency, paid, inv.amount, status)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
