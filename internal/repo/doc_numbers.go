package repo

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Document kinds whose numbers carry the year: PR-2027-0001.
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

// docPrefixFor is the series prefix of a year-stamped number, kind-YYYY,
// where YYYY is the year of at in Africa/Kampala: the document's own date,
// not the year the code was written. 2026-12-31T22:00Z is already 1 January
// 2027 in Kampala, so it gets a 2027 prefix.
func docPrefixFor(kind string, at time.Time) string {
	if at.IsZero() {
		at = time.Now()
	}
	return fmt.Sprintf("%s-%04d", kind, at.In(businessLocation).Year())
}

// docSeries is where a series' numbers are stored. Both names are constants,
// never request input, so they are safe to splice into SQL.
type docSeries struct {
	table  string
	column string
}

// seriesByIndex maps each unique index the insert helpers retry on to the
// column it guards, which is also where the next number is read from.
var seriesByIndex = map[string]docSeries{
	requisitionsDocNoKey:    {"requisitions", "doc_no"},
	purchaseOrdersDocNoKey:  {"purchase_orders", "doc_no"},
	rfqsDocNoKey:            {"rfqs", "doc_no"},
	grnsDocNoKey:            {"grns", "doc_no"},
	contractsDocNoKey:       {"contracts", "doc_no"},
	rfqQuotesDocNoKey:       {"rfq_quotes", "doc_no"},
	paymentsReferenceKey:    {"payments", "reference"},
	supplierReturnsDocNoKey: {"supplier_returns", "doc_no"},
	claimNotesDocNoKey:      {"claim_notes", "doc_no"},
	landedCostsDocNoKey:     {"landed_costs", "doc_no"},
	pettyCashDocNoKey:       {"petty_cash_vouchers", "doc_no"},
}

// Series with no unique index: delivery notes and generated invoice numbers.
var (
	deliveryNoteSeries = docSeries{"delivery_notes", "doc_no"}
	invoiceNoSeries    = docSeries{"invoices", "invoice_no"}
)

// nextSeqNo returns the next number in a series: prefix-0001, prefix-0002, …
// (wider past 9999). It is one past the larger of the highest number of that
// shape already stored and the last number the series handed out, so a number
// is never reused after a delete (gaps are expected). Older numbers were 8 random hex characters (PR-2026-3ab23e73); they
// stay as they are and never count, because only 4 to 6 digits match, so even
// an all-digit hex number (PR-2026-12345678) cannot push the series forward.
//
// A transaction-scoped advisory lock per series makes concurrent creates take
// turns, so two of them never read the same highest number. The unique index
// retry in insertWithFreshNo stays as the backstop for rows written some other
// way (imports, hand fixes).
func nextSeqNo(ctx context.Context, q pgx.Tx, s docSeries, prefix string) (string, error) {
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "docno:"+s.table+":"+prefix); err != nil {
		return "", err
	}
	pattern := "^" + regexp.QuoteMeta(prefix) + "-([0-9]{4,6})$"
	var max int
	if err := q.QueryRow(ctx, `
		SELECT COALESCE(MAX((substring(`+s.column+` FROM $1))::int), 0)
		FROM `+s.table+`
		WHERE `+s.column+` ~ $1`, pattern).Scan(&max); err != nil {
		return "", err
	}
	// The counter remembers the last number handed out, so deleting the
	// newest document never frees its number (migration 075). Reading and
	// writing it under the same advisory lock keeps concurrent creates apart.
	// It is written in the caller's transaction: a create that rolls back
	// hands its number back, one that commits keeps it for good.
	key := s.table + ":" + prefix
	var last int
	err := q.QueryRow(ctx, `SELECT last_no FROM doc_number_counters WHERE series = $1`, key).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	next := max
	if last > next {
		next = last
	}
	next++
	if _, err := q.Exec(ctx, `
		INSERT INTO doc_number_counters (series, last_no) VALUES ($1, $2)
		ON CONFLICT (series) DO UPDATE
		SET last_no = GREATEST(doc_number_counters.last_no, EXCLUDED.last_no), updated_at = now()`, key, next); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%04d", prefix, next), nil
}

// forcedDocNo lets tests hand out chosen numbers for a prefix (to force a
// collision through the real create paths). nil outside tests.
var forcedDocNo func(prefix string) (string, bool)

// seqMint is the mint insertWithFreshNo uses for a series.
func seqMint(prefix, uniqueIndex string) func(ctx context.Context, q pgx.Tx) (string, error) {
	return func(ctx context.Context, q pgx.Tx) (string, error) {
		if forcedDocNo != nil {
			if v, ok := forcedDocNo(prefix); ok {
				return v, nil
			}
		}
		s, ok := seriesByIndex[uniqueIndex]
		if !ok {
			return "", fmt.Errorf("no document series for index %s", uniqueIndex)
		}
		return nextSeqNo(ctx, q, s, prefix)
	}
}

// insertWithDocNo mints the next year-stamped number for kind dated at
// (PR-2027-0001) and runs insert with it; see insertWithFreshNo.
func insertWithDocNo(ctx context.Context, tx pgx.Tx, kind string, at time.Time, uniqueIndex string, insert func(q pgx.Tx, docNo string) error) (string, error) {
	prefix := docPrefixFor(kind, at)
	return insertWithFreshNo(ctx, tx, prefix, seqMint(prefix, uniqueIndex), uniqueIndex, insert)
}

// insertWithPlainDocNo is insertWithDocNo for the numbers that carry no year
// (RFQ-0001, GRN-0001, CNT-0001, QT-0001, PMT-0001).
func insertWithPlainDocNo(ctx context.Context, tx pgx.Tx, prefix, uniqueIndex string, insert func(q pgx.Tx, docNo string) error) (string, error) {
	return insertWithFreshNo(ctx, tx, prefix, seqMint(prefix, uniqueIndex), uniqueIndex, insert)
}

// insertWithFreshNo mints a number with mint and runs insert with it inside a
// savepoint. If the number collides with an existing row's (a unique
// violation on uniqueIndex) the savepoint is rolled back and the next number is
// tried, so the caller's transaction survives. Any other error, including a
// unique violation on a different index, is returned as is. label names the
// document in the give-up error.
func insertWithFreshNo(ctx context.Context, tx pgx.Tx, label string, mint func(ctx context.Context, q pgx.Tx) (string, error), uniqueIndex string, insert func(q pgx.Tx, docNo string) error) (string, error) {
	var lastErr error
	for attempt := 0; attempt < docNoAttempts; attempt++ {
		docNo, err := mint(ctx, tx)
		if err != nil {
			return "", err
		}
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
