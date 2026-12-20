package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A supplier's invoice number is used once per supplier. Two records of one
// document would both be approved here, while finance books the first and
// takes the second for a redelivery, so the two ledgers disagree.

// invoiceNoKeySQL compares numbers the way a person does: "INV-001",
// "inv 001" and "INV/001" are one number. A number with no letters or digits
// is compared as typed.
func invoiceNoKeySQL(expr string) string {
	return `COALESCE(NULLIF(regexp_replace(lower(` + expr + `), '[^[:alnum:]]', '', 'g'), ''), btrim(` + expr + `))`
}

// lockInvoiceNumbers serialises number checks for one supplier until the
// transaction ends, so two people saving the same invoice cannot both pass.
func lockInvoiceNumbers(ctx context.Context, tx pgx.Tx, vendorID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('procurement.invoice_no:' || lower($1), 0))`, strings.TrimSpace(vendorID))
	return err
}

// findInvoiceNo returns the number and status of another invoice from this
// supplier with the same number. bookedOnly looks at approved and paid ones
// only; otherwise every invoice that is not rejected or cancelled counts.
func findInvoiceNo(ctx context.Context, tx pgx.Tx, vendorID, invoiceNo, exceptID string, bookedOnly bool) (no, status string, found bool, err error) {
	if strings.TrimSpace(invoiceNo) == "" {
		return "", "", false, nil
	}
	if err := lockInvoiceNumbers(ctx, tx, vendorID); err != nil {
		return "", "", false, err
	}
	which := `NOT IN ` + invoiceClosedSQL
	if bookedOnly {
		which = `IN ` + invoiceBookedSQL
	}
	err = tx.QueryRow(ctx, `
		SELECT invoice_no, status FROM invoices
		WHERE vendor_id::text = lower($1) AND id::text <> lower($3) AND invoice_no IS NOT NULL
		  AND lower(btrim(status)) `+which+`
		  AND `+invoiceNoKeySQL("invoice_no")+` = `+invoiceNoKeySQL("$2::text")+`
		LIMIT 1`, strings.TrimSpace(vendorID), strings.TrimSpace(invoiceNo), exceptID).Scan(&no, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	return no, status, err == nil, err
}

// assertInvoiceNoFree refuses a number this supplier already used.
func assertInvoiceNoFree(ctx context.Context, tx pgx.Tx, vendorID, invoiceNo, exceptID string) error {
	no, status, found, err := findInvoiceNo(ctx, tx, vendorID, invoiceNo, exceptID, false)
	if err != nil || !found {
		return err
	}
	return fmt.Errorf("%w: this supplier's invoice %s is already recorded (%s)", ErrConflict, no, strings.TrimSpace(status))
}

// possibleDuplicates lists the numbers of this supplier's other open or
// booked invoices with the same amount, currency and date. Suppliers do send
// two equal invoices on one day, so this is a warning, never a refusal.
func possibleDuplicates(ctx context.Context, tx pgx.Tx, id string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT COALESCE(o.invoice_no, '') FROM invoices i
		JOIN invoices o ON o.vendor_id = i.vendor_id AND o.id <> i.id AND o.amount = i.amount
		               AND o.currency = i.currency AND o.invoice_date = i.invoice_date
		WHERE i.id::text = $1 AND i.amount > 0 AND lower(btrim(o.status)) NOT IN `+invoiceClosedSQL+`
		ORDER BY o.invoice_no LIMIT 5`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
