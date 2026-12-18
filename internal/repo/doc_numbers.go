package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Document kinds whose numbers carry the year: PR-2027-xxxxxxxx.
const (
	docKindRequisition   = "PR"
	docKindPurchaseOrder = "PO"
)

// Unique indexes on generated document numbers. doc_no columns come from
// migration 031 (rfq_quotes: 038); payments.reference from 019.
const (
	requisitionsDocNoKey   = "requisitions_doc_no_key"
	purchaseOrdersDocNoKey = "purchase_orders_doc_no_key"
	rfqsDocNoKey           = "rfqs_doc_no_key"
	grnsDocNoKey           = "grns_doc_no_key"
	contractsDocNoKey      = "contracts_doc_no_key"
	rfqQuotesDocNoKey      = "rfq_quotes_doc_no_key"
	paymentsReferenceKey   = "idx_payments_reference"
)

// docNoAttempts bounds how many fresh numbers insertWithDocNo tries before
// giving up. 4 random bytes per kind and year make even a second collision
// vanishingly unlikely; the bound only stops a broken index looping forever.
const docNoAttempts = 3

// docNow is the clock document-creating paths read: the creation date and the
// year in the number both come from it. A var so tests can cross a year end.
var docNow = time.Now

// businessLocation is the platform's business timezone (EAT, UTC+3, no DST).
// The fixed zone is the fallback for images built without zoneinfo.
var businessLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Africa/Kampala"); err == nil {
		return loc
	}
	return time.FixedZone("EAT", 3*60*60)
}()

// newDocNoFor builds a year-stamped document number, kind-YYYY-xxxxxxxx,
// where YYYY is the year of at in Africa/Kampala: the document's own date,
// not the year the code was written. 2026-12-31T22:00Z is already 1 January
// 2027 in Kampala, so it gets a 2027 number.
func newDocNoFor(kind string, at time.Time) string {
	if at.IsZero() {
		at = time.Now()
	}
	return newDocNo(fmt.Sprintf("%s-%04d", kind, at.In(businessLocation).Year()))
}

// insertWithDocNo mints a year-stamped number for kind dated at and runs
// insert with it; see insertWithFreshNo.
func insertWithDocNo(ctx context.Context, tx pgx.Tx, kind string, at time.Time, uniqueIndex string, insert func(q pgx.Tx, docNo string) error) (string, error) {
	return insertWithFreshNo(ctx, tx, kind, func() string { return newDocNoFor(kind, at) }, uniqueIndex, insert)
}

// insertWithPlainDocNo is insertWithDocNo for the numbers that carry no year
// (RFQ-, GRN-, CNT-, QT-, PMT-xxxxxxxx).
func insertWithPlainDocNo(ctx context.Context, tx pgx.Tx, prefix, uniqueIndex string, insert func(q pgx.Tx, docNo string) error) (string, error) {
	return insertWithFreshNo(ctx, tx, prefix, func() string { return plainDocNo(prefix) }, uniqueIndex, insert)
}

// plainDocNo mints the numbers insertWithPlainDocNo tries. A var so tests can
// force a collision through the real create paths.
var plainDocNo = newDocNo

// insertWithFreshNo mints a number with mint and runs insert with it inside a
// savepoint. If the number collides with an existing row's (a unique
// violation on uniqueIndex) the savepoint is rolled back and a fresh number is
// tried, so the caller's transaction survives. Any other error, including a
// unique violation on a different index, is returned as is. label names the
// document in the give-up error.
func insertWithFreshNo(ctx context.Context, tx pgx.Tx, label string, mint func() string, uniqueIndex string, insert func(q pgx.Tx, docNo string) error) (string, error) {
	var lastErr error
	for attempt := 0; attempt < docNoAttempts; attempt++ {
		docNo := mint()
		sp, err := tx.Begin(ctx)
		if err != nil {
			return "", err
		}
		if err := insert(sp, docNo); err != nil {
			_ = sp.Rollback(ctx)
			if isUniqueViolationOn(err, uniqueIndex) {
				lastErr = err
				continue
			}
			return "", err
		}
		if err := sp.Commit(ctx); err != nil {
			return "", err
		}
		return docNo, nil
	}
	return "", fmt.Errorf("could not mint a unique %s number after %d attempts: %w", label, docNoAttempts, lastErr)
}

// isUniqueViolationOn reports whether err is a unique violation (23505) on the
// named constraint or index.
func isUniqueViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}
