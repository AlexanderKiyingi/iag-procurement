package repo

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/models"
)

// Phase 3 of the procurement gap plan: the three-way match is made against
// what was actually received (value and quantity), checks the PO's vendor and
// currency, keeps cumulative invoicing on a PO within its total plus the
// tolerance, and applies the configured variance tolerance. Approval (D5) is
// what sends the invoice to finance, and an approved invoice is locked.

// Match statuses, in the order they are checked.
const (
	MatchNoPO             = "No PO"
	MatchVendorMismatch   = "Vendor mismatch"
	MatchCurrencyMismatch = "Currency mismatch"
	MatchPendingGRN       = "Pending GRN"
	MatchOverInvoiced     = "Over-invoiced"
	MatchAmountVariance   = "Amount variance"
	MatchQuantityVariance = "Quantity variance"
	MatchMatched          = "Matched"
)

// invoiceEnteredBySQL is the person who brought an invoice into the approval
// flow: the buyer who accepted a portal invoice, else whoever recorded it.
const invoiceEnteredBySQL = `COALESCE(NULLIF(reviewed_by, ''), created_by)`

// assertNotEnteredBy refuses approval by the person who entered the invoice.
// One whose entry is not on record can be approved by anyone allowed to.
func assertNotEnteredBy(ctx context.Context, tx pgx.Tx, id, actor string) error {
	var enteredBy string
	if err := tx.QueryRow(ctx, `SELECT `+invoiceEnteredBySQL+` FROM invoices WHERE id::text = $1`, id).Scan(&enteredBy); err != nil {
		return err
	}
	if actorsOverlap(enteredBy, actor) {
		return fmt.Errorf("%w: you entered this invoice; another person must approve it", ErrForbidden)
	}
	return nil
}

// invoiceSelectCols is the column list every invoice read uses, in the order
// scanInvoice expects.
const invoiceSelectCols = `id, COALESCE(invoice_no, ''), invoice_no, vendor_id, po_id, grn_id, amount, amount_paid, currency, status,
	match_status, invoice_date, payment_date, payment_method, variance_resolution, due_date,
	quantity, vat_amount, tax_code, received_value, invoiced_to_date, vendor_mismatch, currency_mismatch,
	approved_at, approved_by, submitted_via, supplier_note, review_note,
	` + invoiceEnteredBySQL + `, efris_number`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanInvoice(r rowScanner) (models.Invoice, error) {
	var inv models.Invoice
	var idate, pdate, ddate *time.Time
	var approvedAt *time.Time
	if err := r.Scan(&inv.ID, &inv.DocNo, &inv.InvoiceNo, &inv.VendorID, &inv.PoID, &inv.GrnID, &inv.Amount, &inv.AmountPaid,
		&inv.Currency, &inv.Status, &inv.MatchStatus, &idate, &pdate, &inv.PaymentMethod, &inv.VarianceResolution, &ddate,
		&inv.Quantity, &inv.VatAmount, &inv.TaxCode, &inv.ReceivedValue, &inv.InvoicedToDate, &inv.VendorMismatch, &inv.CurrencyMismatch,
		&approvedAt, &inv.ApprovedBy, &inv.SubmittedVia, &inv.SupplierNote, &inv.ReviewNote, &inv.EnteredBy, &inv.EfrisNumber); err != nil {
		return inv, err
	}
	inv.InvoiceDate = dayStr(idate)
	inv.PaymentDate = dayStr(pdate)
	inv.DueDate = dayStr(ddate)
	if approvedAt != nil {
		inv.ApprovedAt = approvedAt.UTC().Format(time.RFC3339)
	}
	return inv, nil
}

// invoiceBooked reports a status at or past approval: the invoice has gone to
// finance, so it is locked (a credit or debit note is the correction path).
func invoiceBooked(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "approved", "paid", "part paid", "partially paid":
		return true
	}
	return false
}

// invoiceBookedSQL are the statuses of invoices booked in finance: what they
// claim is no longer available to match another invoice against. Invoices
// still pending do not count, so two drafts for one delivery can both be
// entered; the first approved wins and the other re-matches.
const invoiceBookedSQL = `('approved','paid','part paid','partially paid')`

// invoiceClosedSQL are invoices that no longer claim against their PO.
const invoiceClosedSQL = `('rejected','cancelled','canceled','void')`

// invoiceClosed is invoiceClosedSQL for a status in hand.
func invoiceClosed(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "rejected", "cancelled", "canceled", "void":
		return true
	}
	return false
}

// invoiceMatch is one evaluation of the three-way match.
type invoiceMatch struct {
	Status           string
	GrnID            *string
	ReceivedValue    float64
	InvoicedToDate   float64
	VendorMismatch   bool
	CurrencyMismatch bool
	// expected is the received value not yet claimed by booked invoices; net
	// is this invoice's amount less VAT.
	expected, net float64
}

// matchInvoice runs the three-way match for an invoice (invoiceID may be ""
// for one not yet inserted) inside the caller's transaction.
func (p *Procurement) matchInvoice(ctx context.Context, tx pgx.Tx, invoiceID, vendorID string, poID *string, currency string,
	amount, vat float64, quantity *float64) (invoiceMatch, error) {
	m := invoiceMatch{net: amount - vat}
	pid := ""
	if poID != nil {
		pid = strings.TrimSpace(*poID)
	}
	if pid == "" {
		m.Status = MatchNoPO
		return m, nil
	}
	var poVendor, poCurrency string
	var poTotal float64
	err := tx.QueryRow(ctx, `SELECT vendor_id::text, COALESCE(currency, ''), total FROM purchase_orders WHERE id::text = $1`, pid).
		Scan(&poVendor, &poCurrency, &poTotal)
	if errors.Is(err, pgx.ErrNoRows) {
		m.Status = MatchNoPO
		return m, nil
	}
	if err != nil {
		return m, err
	}
	m.VendorMismatch = strings.TrimSpace(vendorID) != poVendor
	m.CurrencyMismatch = currencyOrBase(currency) != currencyOrBase(poCurrency)

	// Received value: what posting recognised for each receipt (capped at the
	// PO), or the line value of a legacy receipt that was never recognised.
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(CASE WHEN g.budget_recognized THEN g.recognized_amount
		                         ELSE (SELECT COALESCE(SUM(gl.qty * gl.unit_price), 0) FROM grn_lines gl WHERE gl.grn_id = g.id) END), 0)
		FROM grns g
		WHERE g.po_id::text = $1 AND lower(g.status) IN ('posted','received')`, pid).Scan(&m.ReceivedValue); err != nil {
		return m, err
	}
	// Goods sent back are not received: what the supplier may bill is the value
	// net of returns, and a claim note takes its amount off what was billed.
	var returned, claimed, claimedQty float64
	if err := tx.QueryRow(ctx, `SELECT `+sentReturnValueSQL, pid).Scan(&returned); err != nil {
		return m, err
	}
	m.ReceivedValue = math.Max(m.ReceivedValue-returned, 0)
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(c.net_amount), 0), COALESCE(SUM(c.quantity), 0)
		FROM claim_notes c JOIN invoices i ON i.id = c.invoice_id
		WHERE c.po_id::text = $1 AND i.id::text <> $2 AND lower(i.status) IN `+invoiceBookedSQL, pid, invoiceID).Scan(&claimed, &claimedQty); err != nil {
		return m, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT id FROM grns WHERE po_id::text = $1 AND lower(status) IN ('posted','received')
		ORDER BY received_date DESC NULLS LAST, id DESC LIMIT 1`, pid).Scan(&m.GrnID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return m, err
	}
	var invoicedQty float64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount - vat_amount), 0), COALESCE(SUM(quantity), 0)
		FROM invoices
		WHERE po_id::text = $1 AND id::text <> $2 AND lower(status) IN `+invoiceBookedSQL, pid, invoiceID).
		Scan(&m.InvoicedToDate, &invoicedQty); err != nil {
		return m, err
	}
	m.InvoicedToDate -= claimed
	invoicedQty -= claimedQty
	m.expected = m.ReceivedValue - m.InvoicedToDate
	tol := p.invoiceVariancePct / 100

	switch {
	case m.VendorMismatch:
		m.Status = MatchVendorMismatch
		return m, nil
	case m.CurrencyMismatch:
		m.Status = MatchCurrencyMismatch
		return m, nil
	case m.GrnID == nil:
		m.Status = MatchPendingGRN
		return m, nil
	case m.InvoicedToDate+m.net > poTotal*(1+tol)+0.01:
		m.Status = MatchOverInvoiced
		return m, nil
	}
	if math.Abs(m.net-m.expected) > math.Max(0.01, math.Abs(m.expected)*tol) {
		m.Status = MatchAmountVariance
		return m, nil
	}
	if quantity != nil {
		var lines int
		var receivedQty float64
		if err := tx.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(received_qty), 0) FROM po_lines WHERE po_id::text = $1`, pid).
			Scan(&lines, &receivedQty); err != nil {
			return m, err
		}
		if lines > 0 {
			expQty := receivedQty - invoicedQty
			if math.Abs(*quantity-expQty) > math.Max(1e-6, math.Abs(expQty)*tol) {
				m.Status = MatchQuantityVariance
				return m, nil
			}
		}
	}
	m.Status = MatchMatched
	return m, nil
}

// storeInvoiceMatch writes a match result onto the invoice row.
func storeInvoiceMatch(ctx context.Context, tx pgx.Tx, id string, m invoiceMatch) error {
	_, err := tx.Exec(ctx, `
		UPDATE invoices SET match_status = $2, grn_id = COALESCE($3, grn_id), received_value = $4, invoiced_to_date = $5,
		       vendor_mismatch = $6, currency_mismatch = $7
		WHERE id = $1`, id, m.Status, m.GrnID, m.ReceivedValue, m.InvoicedToDate, m.VendorMismatch, m.CurrencyMismatch)
	return err
}

// rematchInvoice recomputes and stores the match of one invoice from its row.
func (p *Procurement) rematchInvoice(ctx context.Context, tx pgx.Tx, id string) (invoiceMatch, error) {
	var vendorID, currency string
	var poID *string
	var amount, vat float64
	var qty *float64
	if err := tx.QueryRow(ctx, `SELECT vendor_id::text, po_id::text, amount, vat_amount, quantity, currency FROM invoices WHERE id = $1`, id).
		Scan(&vendorID, &poID, &amount, &vat, &qty, &currency); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return invoiceMatch{}, ErrNotFound
		}
		return invoiceMatch{}, err
	}
	m, err := p.matchInvoice(ctx, tx, id, vendorID, poID, currency, amount, vat, qty)
	if err != nil {
		return m, err
	}
	return m, storeInvoiceMatch(ctx, tx, id, m)
}

// refreshInvoiceMatchesForPO re-runs the match for every open (not yet booked)
// invoice on a PO, after a receipt changes what was received. An invoice
// entered before the goods arrived moves from "Pending GRN" to "Matched"
// without anyone touching it.
func (p *Procurement) refreshInvoiceMatchesForPO(ctx context.Context, tx pgx.Tx, poID string) error {
	poID = strings.TrimSpace(poID)
	if poID == "" {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id::text, status FROM invoices WHERE po_id::text = $1 AND lower(status) NOT IN `+invoiceClosedSQL, poID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			rows.Close()
			return err
		}
		if !invoiceBooked(status) {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := p.rematchInvoice(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// approvalGate decides whether a match allows approval. A matched invoice
// passes. An amount variance beyond the tolerance needs a recorded variance
// resolution, and even then only an under-claim (less than the received,
// uninvoiced value) can be cleared: nothing is approved for more than was
// received. Every other status blocks.
func (p *Procurement) approvalGate(m invoiceMatch, resolution string) error {
	switch m.Status {
	case MatchMatched:
		return nil
	case MatchAmountVariance:
		if err := invoiceVarianceGate(m.net, m.expected, p.invoiceVariancePct, resolution); err != nil {
			return err
		}
		if m.net <= m.expected+0.005 {
			return nil
		}
	}
	return fmt.Errorf("%w: invoice cannot be approved while three-way match is %q", ErrConflict, m.Status)
}

// enqueueInvoiceReceived writes procurement.invoice.received into the outbox in
// the invoice-approval transaction (decision D5), so finance's AP item commits
// atomically with the approval. The document ref is the invoice number (or id)
// and the vendor ref the vendor id, exactly as before, so finance's payment
// writeback still matches. No-op when the outbox is not configured.
func (p *Procurement) enqueueInvoiceReceived(ctx context.Context, tx pgx.Tx, inv *models.Invoice) error {
	if p.outbox == nil || inv == nil {
		return nil
	}
	docRef := inv.ID
	if inv.InvoiceNo != nil && strings.TrimSpace(*inv.InvoiceNo) != "" {
		docRef = strings.TrimSpace(*inv.InvoiceNo)
	}
	day := func(d string) *time.Time {
		t, err := time.Parse("2006-01-02", d)
		if err != nil {
			return nil
		}
		return &t
	}
	due, invoiced := day(inv.DueDate), day(inv.InvoiceDate)
	given := due != nil
	if !given {
		due = invoiced
	}
	poRef := ""
	if inv.PoID != nil {
		poRef = strings.TrimSpace(*inv.PoID)
	}
	var partyID, dept string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(party_id::text, '') FROM vendors WHERE id::text = $1`, inv.VendorID).Scan(&partyID); err != nil &&
		!errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if poRef != "" {
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(btrim(r.dept), ''), NULLIF(btrim(b.dept), ''), '')
			FROM purchase_orders po
			LEFT JOIN requisitions r ON r.id = po.requisition_id
			LEFT JOIN budgets b ON b.id = po.budget_id
			WHERE po.id::text = $1`, poRef).Scan(&dept); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	vat := ""
	if inv.VatAmount != 0 {
		vat = fmt.Sprintf("%.2f", inv.VatAmount)
	}
	qty := ""
	if inv.Quantity != nil && *inv.Quantity > 0 {
		qty = strconv.FormatFloat(*inv.Quantity, 'f', -1, 64)
	} else if poRef != "" {
		// No quantity on the invoice: the only one on its PO claims what was
		// received. With other invoices on the PO there is no honest number.
		var others int
		var received float64
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT COUNT(*) FROM invoices WHERE po_id::text = $1 AND id::text <> $2 AND lower(status) IN `+invoiceBookedSQL+`),
			       (SELECT COALESCE(SUM(received_qty), 0) FROM po_lines WHERE po_id::text = $1)`, poRef, inv.ID).
			Scan(&others, &received); err != nil {
			return err
		}
		if others == 0 && received > 0 {
			qty = strconv.FormatFloat(received, 'f', -1, 64)
		}
	}
	key, payload, err := events.BuildInvoiceReceived(events.InvoiceReceived{
		DocumentRef: docRef, VendorRef: inv.VendorID, PartyID: partyID,
		Amount: fmt.Sprintf("%.2f", inv.Amount), Currency: currencyOrBase(inv.Currency),
		PoRef: poRef, DueDate: due, DueDateGiven: given, InvoiceDate: invoiced, Dept: CanonicalDeptCode(dept),
		VatAmount: vat, TaxCode: strings.TrimSpace(inv.TaxCode), Quantity: qty,
		EfrisNumber: strings.TrimSpace(inv.EfrisNumber),
	})
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeInvoiceReceived, key, payload)
}

// logIfUnapprovedPayment notes a settlement finance reports against an invoice
// procurement never approved (booked before D5, or by hand in finance). The
// payment is still recorded: finance has already paid, and hiding that would
// leave procurement claiming money is owed that is not.
func logIfUnapprovedPayment(invoiceID, status, paymentRef string) {
	if invoiceBooked(status) {
		return
	}
	log.Printf("procurement: payment %s recorded against invoice %s in status %q (not approved in procurement)", paymentRef, invoiceID, status)
}
