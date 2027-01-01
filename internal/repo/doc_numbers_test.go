package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"iag-procurement/backend/internal/models"
)

// numberedRequisition is a requisition number of any year, so tests keep
// passing after New Year.
var numberedRequisition = regexp.MustCompile(`^PR-20\d\d-`)

func TestNewDocNoForUsesKampalaYear(t *testing.T) {
	cases := []struct {
		name string
		at   time.Time
		want string
	}{
		{"mid 2026", time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC), "PR-2026-"},
		{"last UTC hour still 2026 in Kampala", time.Date(2026, 12, 31, 20, 59, 59, 0, time.UTC), "PR-2026-"},
		{"22:00Z on 31 Dec is already 2027 in Kampala", time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC), "PR-2027-"},
		{"21:00Z on 31 Dec is midnight in Kampala", time.Date(2026, 12, 31, 21, 0, 0, 0, time.UTC), "PR-2027-"},
		{"2027 proper", time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC), "PR-2027-"},
		{"2030", time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC), "PR-2030-"},
	}
	for _, c := range cases {
		got := docPrefixFor(docKindRequisition, c.at) + "-"
		if got != c.want {
			t.Errorf("%s: docPrefixFor(%s) = %q, want %q", c.name, c.at.Format(time.RFC3339), got, c.want)
		}
	}
	if got := docPrefixFor(docKindPurchaseOrder, time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC)); got != "PO-2027" {
		t.Errorf("PO at the year boundary = %q, want PO-2027", got)
	}
}

// No call site may write a year into a document number prefix again: every
// year-stamped number goes through insertWithDocNo / docPrefixFor.
func TestNoHardcodedYearInDocNumbers(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	literal := regexp.MustCompile(`(?:insertWithPlainDocNo\([^,]+,[^,]+,|nextSeqNo\([^,]+,[^,]+,[^,]+,)\s*"[^"]*\d{4}[^"]*"`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range literal.FindAll(src, -1) {
			t.Errorf("%s: %s hardcodes a year; use insertWithDocNo(kind, date)", f, m)
		}
	}
}

func TestIsUniqueViolationOn(t *testing.T) {
	hit := &pgconn.PgError{Code: "23505", ConstraintName: requisitionsDocNoKey}
	if !isUniqueViolationOn(hit, requisitionsDocNoKey) {
		t.Error("23505 on the doc_no index not recognised")
	}
	if isUniqueViolationOn(&pgconn.PgError{Code: "23505", ConstraintName: "requisitions_origin_key"}, requisitionsDocNoKey) {
		t.Error("a unique violation on another index must not be retried")
	}
	if isUniqueViolationOn(errors.New("boom"), requisitionsDocNoKey) {
		t.Error("a plain error is not a unique violation")
	}
}

// Every path that mints a PR or PO number, run on 2026-12-31T22:00Z (already
// 1 January 2027 in Kampala), must label it 2027.
func TestDocNumbersCrossTheYearEnd(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()

	boundary := time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC)
	prev := docNow
	docNow = func() time.Time { return boundary }
	t.Cleanup(func() { docNow = prev })

	want := func(what, got, prefix string) {
		t.Helper()
		if !strings.HasPrefix(got, prefix) {
			t.Errorf("%s: number %q, want %s…", what, got, prefix)
		}
	}

	// CreateRequisition + CreatePurchaseOrder (through the fixtures).
	_, _, _, poID := receivingFixture(t, p, ctx, 100)
	po, err := p.GetPurchaseOrder(ctx, poID)
	if err != nil {
		t.Fatalf("get po: %v", err)
	}
	want("CreatePurchaseOrder", po.DocNo, "PO-2027-")

	f := tenderSetup(t, p, ctx, 1)
	var reqNo string
	if err := pool.QueryRow(ctx, `SELECT doc_no FROM requisitions WHERE id::text = $1`, f.reqID).Scan(&reqNo); err != nil {
		t.Fatalf("get requisition: %v", err)
	}
	want("CreateRequisition", reqNo, "PR-2027-")

	// AwardRfq raises a PO.
	unsealed := false
	actor := "buyer-" + uuid.NewString()
	rfq, err := p.CreateRfq(ctx, RfqInput{Title: "Year end " + uuid.NewString(), RequisitionID: f.reqID,
		Invited: f.vendors, Sealed: &unsealed, Lines: []RfqLineInput{{ItemID: f.items[0], Qty: 1}}}, actor)
	if err != nil {
		t.Fatalf("rfq: %v", err)
	}
	q, err := p.CreateRfqQuote(ctx, rfq.ID, QuoteInput{VendorID: f.vendors[0], Currency: "UGX",
		Lines: []QuoteLineInput{{RfqLineID: rfq.Lines[0].ID, UnitPrice: 250}}}, actor)
	if err != nil {
		t.Fatalf("quote: %v", err)
	}
	awarded, err := p.AwardRfq(ctx, rfq.ID, q.ID, "", "only bidder", "", nil, actor)
	if err != nil {
		t.Fatalf("award: %v", err)
	}
	want("AwardRfq", awarded.DocNo, "PO-2027-")

	// Inbound request from another service.
	in, err := p.ImportProcurementRequest(ctx, "fleet", "ref-"+uuid.NewString(), "Tyres", "Fleet",
		"driver@x", "", 100, "UGX", "", "", "evt-"+uuid.NewString())
	if err != nil {
		t.Fatalf("inbound: %v", err)
	}
	want("ImportProcurementRequest", in.DocNo, "PR-2027-")

	// Project Management import.
	pm, err := p.ImportPMRequisition(ctx, PMImport{PMID: "pm-" + uuid.NewString(), Kind: PMKindCash, Title: "Spanners",
		Dept: "Maint", Requester: "x@y", Priority: "Medium", Total: 100, Currency: "UGX", SourceEventID: "evt"})
	if err != nil {
		t.Fatalf("pm import: %v", err)
	}
	want("ImportPMRequisition", pm.DocNo, "PR-2027-")
}

// A number that collides with an existing row's is replaced with a fresh one
// and the surrounding transaction carries on.
func TestInsertWithDocNoRetriesOnCollision(t *testing.T) {
	pool, _ := budgetControlPool(t)
	ctx := context.Background()
	takenNo := "PR-2027-" + uuid.NewString()[:8]
	if _, err := pool.Exec(ctx, `INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency) VALUES ($1,'Taken','Ops','t','Medium','Draft',now(),1,'UGX')`, takenNo); err != nil {
		t.Fatalf("seed taken number: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	attempts := 0
	var id string
	got, err := insertWithDocNo(ctx, tx, docKindRequisition, time.Now(), requisitionsDocNoKey, func(q pgx.Tx, docNo string) error {
		attempts++
		if attempts == 1 {
			docNo = takenNo // force the collision
		}
		return q.QueryRow(ctx, `INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency)
			VALUES ($1,'Retry','Ops','t','Medium','Draft',now(),1,'UGX') RETURNING id`, docNo).Scan(&id)
	})
	if err != nil {
		t.Fatalf("insertWithDocNo: %v", err)
	}
	if attempts != 2 || got == takenNo || id == "" {
		t.Fatalf("attempts=%d got=%q id=%q, want a second attempt with a fresh number", attempts, got, id)
	}
	// The outer transaction is still usable after the rolled-back savepoint.
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM requisitions WHERE doc_no = $1`, got).Scan(&n); err != nil || n != 1 {
		t.Fatalf("after retry: n=%d err=%v", n, err)
	}

	// Collisions every time give up with an error rather than loop.
	_, err = insertWithDocNo(ctx, tx, docKindRequisition, time.Now(), requisitionsDocNoKey, func(q pgx.Tx, _ string) error {
		_, err := q.Exec(ctx, `INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency)
			VALUES ($1,'Retry','Ops','t','Medium','Draft',now(),1,'UGX')`, takenNo)
		return err
	})
	if err == nil || !isUniqueViolationOn(err, requisitionsDocNoKey) {
		t.Fatalf("persistent collision: err=%v, want a wrapped unique violation", err)
	}
}

// forcePlainDocNos makes the next plain numbers minted for prefix come from
// seq (the last one repeating); other prefixes mint as usual.
func forcePlainDocNos(t *testing.T, prefix string, seq ...string) *int {
	t.Helper()
	prev := forcedDocNo
	calls := 0
	forcedDocNo = func(p string) (string, bool) {
		if p != prefix {
			if prev != nil {
				return prev(p)
			}
			return "", false
		}
		calls++
		if calls <= len(seq) {
			return seq[calls-1], true
		}
		return seq[len(seq)-1], true
	}
	t.Cleanup(func() { forcedDocNo = prev })
	return &calls
}

// An RFQ or GRN whose first number is already taken gets a fresh one, and the
// rest of the create (lines, audit, commit) goes through.
func TestPlainDocNumbersRetryOnCollision(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()

	// RFQ: take a number with one RFQ, then force the next to reuse it.
	f := tenderSetup(t, p, ctx, 1)
	actor := "buyer-" + uuid.NewString()
	newRfq := func() (*models.Rfq, error) {
		return p.CreateRfq(ctx, RfqInput{Title: "Clash " + uuid.NewString(), RequisitionID: f.reqID,
			Invited: f.vendors, Lines: []RfqLineInput{{ItemID: f.items[0], Qty: 1}}}, actor)
	}
	takenRfq := "RFQ-" + uuid.NewString()[:8]
	calls := forcePlainDocNos(t, "RFQ", takenRfq, "RFQ-"+uuid.NewString()[:8])
	first, err := newRfq()
	if err != nil || first.DocNo != takenRfq {
		t.Fatalf("seed rfq: docNo=%v err=%v", first, err)
	}
	*calls = 0
	rfq, err := newRfq()
	if err != nil {
		t.Fatalf("rfq after a clash: %v", err)
	}
	if *calls != 2 || rfq.DocNo == takenRfq || !strings.HasPrefix(rfq.DocNo, "RFQ-") || len(rfq.Lines) != 1 {
		t.Fatalf("rfq: mints=%d docNo=%q lines=%d, want a second number and the line saved", *calls, rfq.DocNo, len(rfq.Lines))
	}

	// GRN: same, through a real PO.
	vendorID, itemID, _, poID := receivingFixture(t, p, ctx, 100)
	takenGrn := "GRN-" + uuid.NewString()[:8]
	if _, err := pool.Exec(ctx, `INSERT INTO grns (doc_no, vendor_id, received_date, received_by, status) VALUES ($1,$2,CURRENT_DATE,'t','Draft')`,
		takenGrn, vendorID); err != nil {
		t.Fatalf("seed grn: %v", err)
	}
	calls = forcePlainDocNos(t, "GRN", takenGrn, "GRN-"+uuid.NewString()[:8])
	g, err := p.CreateGrn(ctx, vendorID, &poID, "receiver", "Draft", nil,
		[]models.GrnLine{{ItemID: itemID, Qty: 0.5, UnitPrice: 100}}, false, "", "Main", "", "tester")
	if err != nil {
		t.Fatalf("grn after a clash: %v", err)
	}
	if *calls != 2 || g.DocNo == takenGrn || !strings.HasPrefix(g.DocNo, "GRN-") {
		t.Fatalf("grn: mints=%d docNo=%q, want a second number", *calls, g.DocNo)
	}
	var lines int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM grn_lines WHERE grn_id::text = $1`, g.ID).Scan(&lines); err != nil || lines != 1 {
		t.Fatalf("grn lines after retry: n=%d err=%v", lines, err)
	}

	// A number that clashes on every attempt gives up with an error and
	// leaves nothing behind.
	calls = forcePlainDocNos(t, "GRN", takenGrn)
	var before int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM grns WHERE vendor_id::text = $1`, vendorID).Scan(&before)
	_, err = p.CreateGrn(ctx, vendorID, &poID, "receiver", "Draft", nil,
		[]models.GrnLine{{ItemID: itemID, Qty: 0.1, UnitPrice: 100}}, false, "", "Main", "", "tester")
	if err == nil || !isUniqueViolationOn(err, grnsDocNoKey) || *calls != docNoAttempts {
		t.Fatalf("persistent grn clash: err=%v mints=%d, want a wrapped unique violation after %d", err, *calls, docNoAttempts)
	}
	var after int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM grns WHERE vendor_id::text = $1`, vendorID).Scan(&after)
	if after != before {
		t.Fatalf("grns for vendor went %d -> %d after a failed create", before, after)
	}
	calls = forcePlainDocNos(t, "RFQ", takenRfq)
	if _, err := newRfq(); err == nil || !isUniqueViolationOn(err, rfqsDocNoKey) || *calls != docNoAttempts {
		t.Fatalf("persistent rfq clash: err=%v mints=%d", err, *calls)
	}
}

// Only the doc-number index is retried: a clash on another unique index
// (here the one-copy-per-CM-contract key) comes back untouched, first time.
func TestPlainDocNoDoesNotRetryOtherUniqueIndexes(t *testing.T) {
	pool, _ := budgetControlPool(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	cmID := uuid.NewString()
	ins := func(q pgx.Tx, docNo string) error {
		_, err := q.Exec(ctx, `INSERT INTO contracts (doc_no, title, value, currency, status, committed_volume, notes, source, cm_contract_id)
			VALUES ($1,'CM copy',0,'UGX','Active',0,'',$2,$3)`, docNo, SourceContractManagement, cmID)
		return err
	}
	if _, err := insertWithPlainDocNo(ctx, tx, "CNT", contractsDocNoKey, ins); err != nil {
		t.Fatalf("first copy: %v", err)
	}
	attempts := 0
	_, err = insertWithPlainDocNo(ctx, tx, "CNT", contractsDocNoKey, func(q pgx.Tx, docNo string) error {
		attempts++
		return ins(q, docNo)
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName == contractsDocNoKey || attempts != 1 {
		t.Fatalf("other-index clash: err=%v attempts=%d, want it returned after one attempt", err, attempts)
	}
	// The transaction is still usable.
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM contracts WHERE cm_contract_id = $1`, cmID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("after other-index clash: n=%d err=%v", n, err)
	}
}

// Numbers run in order within a series, and the old random numbers (even an
// all-digit one) never move the series forward.
func TestDocNumbersAreSequential(t *testing.T) {
	pool, _ := budgetControlPool(t)
	ctx := context.Background()
	// A year no other test writes, cleared first so reruns on the same
	// database start from an empty series.
	at := time.Date(2031, 5, 1, 9, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `DELETE FROM requisitions WHERE doc_no LIKE 'PR-2031-%' OR doc_no LIKE 'PR-2032-%'`); err != nil {
		t.Fatalf("clear series: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM doc_number_counters WHERE series IN ('requisitions:PR-2031', 'requisitions:PR-2032')`); err != nil {
		t.Fatalf("clear counters: %v", err)
	}
	seed := func(no string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency)
			VALUES ($1,'Seed','Ops','t','Medium','Draft',now(),1,'UGX')`, no); err != nil {
			t.Fatalf("seed %s: %v", no, err)
		}
	}
	seed("PR-2031-12345678") // old style, all digits: must be ignored
	seed("PR-2031-3ab23e73") // old style hex
	ins := func() string {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		got, err := insertWithDocNo(ctx, tx, docKindRequisition, at, requisitionsDocNoKey, func(q pgx.Tx, docNo string) error {
			_, err := q.Exec(ctx, `INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency)
				VALUES ($1,'Seq','Ops','t','Medium','Draft',now(),1,'UGX')`, docNo)
			return err
		})
		if err != nil {
			t.Fatalf("insertWithDocNo: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if a, b := ins(), ins(); a != "PR-2031-0001" || b != "PR-2031-0002" {
		t.Fatalf("got %q then %q, want PR-2031-0001 then PR-2031-0002", a, b)
	}
	seed("PR-2031-0041") // a hand-entered number in the series moves it on
	if c := ins(); c != "PR-2031-0042" {
		t.Fatalf("after PR-2031-0041 got %q, want PR-2031-0042", c)
	}
	// Another year is its own series.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if n, err := nextSeqNo(ctx, tx, seriesByIndex[requisitionsDocNoKey], "PR-2032"); err != nil || n != "PR-2032-0001" {
		t.Fatalf("PR-2032: got %q err=%v", n, err)
	}
	// Every index the helpers retry on has a series to read from.
	for _, idx := range []string{requisitionsDocNoKey, purchaseOrdersDocNoKey, rfqsDocNoKey, grnsDocNoKey, contractsDocNoKey, rfqQuotesDocNoKey, paymentsReferenceKey} {
		s, ok := seriesByIndex[idx]
		if !ok {
			t.Errorf("no series for %s", idx)
			continue
		}
		if _, err := nextSeqNo(ctx, tx, s, "ZZ"); err != nil {
			t.Errorf("%s (%s.%s): %v", idx, s.table, s.column, err)
		}
	}
	for _, s := range []docSeries{deliveryNoteSeries, invoiceNoSeries} {
		if _, err := nextSeqNo(ctx, tx, s, "ZZ"); err != nil {
			t.Errorf("%s.%s: %v", s.table, s.column, err)
		}
	}
}

// Every unique index a numbering helper is called with must map to the column
// its next number is read from; a missing one fails the create at run time.
func TestEveryNumberedIndexHasASeries(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`insertWith(?:Plain)?DocNo\(ctx, tx, [^,]+, (?:[^,]+, )?([A-Za-z]+DocNoKey|[A-Za-z]+ReferenceKey),`)
	known := map[string]string{
		"requisitionsDocNoKey": requisitionsDocNoKey, "purchaseOrdersDocNoKey": purchaseOrdersDocNoKey,
		"rfqsDocNoKey": rfqsDocNoKey, "grnsDocNoKey": grnsDocNoKey, "contractsDocNoKey": contractsDocNoKey,
		"rfqQuotesDocNoKey": rfqQuotesDocNoKey, "paymentsReferenceKey": paymentsReferenceKey,
		"supplierReturnsDocNoKey": supplierReturnsDocNoKey, "claimNotesDocNoKey": claimNotesDocNoKey,
		"landedCostsDocNoKey": landedCostsDocNoKey, "pettyCashDocNoKey": pettyCashDocNoKey,
	}
	seen := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "doc_numbers.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range call.FindAllSubmatch(src, -1) {
			seen++
			name := string(m[1])
			idx, ok := known[name]
			if !ok {
				t.Errorf("%s: %s is not listed in this test; add it here and to seriesByIndex", f, name)
				continue
			}
			if _, ok := seriesByIndex[idx]; !ok {
				t.Errorf("%s: %s has no entry in seriesByIndex", f, name)
			}
		}
	}
	if seen < 10 {
		t.Fatalf("matched only %d numbering calls; the pattern no longer fits the code", seen)
	}
}

// Deleting the newest document never frees its number for the next one
// (plan P1): PR-2026-0014 and PO-2026-0001 were each handed out twice live.
// A create that rolls back does hand its number back.
func TestDocNumbersAreNeverReused(t *testing.T) {
	pool, _ := budgetControlPool(t)
	ctx := context.Background()
	at := time.Date(2033, 3, 1, 9, 0, 0, 0, time.UTC)
	for _, q := range []string{
		`DELETE FROM requisitions WHERE doc_no LIKE 'PR-2033-%'`,
		`DELETE FROM doc_number_counters WHERE series = 'requisitions:PR-2033'`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("clear: %v", err)
		}
	}
	create := func(commit bool) string {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		no, err := insertWithDocNo(ctx, tx, docKindRequisition, at, requisitionsDocNoKey, func(q pgx.Tx, docNo string) error {
			_, err := q.Exec(ctx, `INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency)
				VALUES ($1,'NoReuse','Ops','t','Medium','Draft',now(),1,'UGX')`, docNo)
			return err
		})
		if err != nil {
			t.Fatalf("insertWithDocNo: %v", err)
		}
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return no
	}
	if a, b := create(true), create(true); a != "PR-2033-0001" || b != "PR-2033-0002" {
		t.Fatalf("got %q then %q", a, b)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM requisitions WHERE doc_no = 'PR-2033-0002'`); err != nil {
		t.Fatal(err)
	}
	if c := create(true); c != "PR-2033-0003" {
		t.Fatalf("after deleting the newest got %q, want PR-2033-0003 (0002 must not come back)", c)
	}
	// Every row deleted: the series still carries on.
	if _, err := pool.Exec(ctx, `DELETE FROM requisitions WHERE doc_no LIKE 'PR-2033-%'`); err != nil {
		t.Fatal(err)
	}
	if d := create(false); d != "PR-2033-0004" {
		t.Fatalf("after deleting all got %q, want PR-2033-0004", d)
	}
	// That create rolled back, so 0004 was never used and is handed out again.
	if e := create(true); e != "PR-2033-0004" {
		t.Fatalf("after a rolled-back create got %q, want PR-2033-0004", e)
	}
	// The plain series without a unique index (invoices) never go back either.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM doc_number_counters WHERE series = 'invoices:ZZNR'`); err != nil {
		t.Fatal(err)
	}
	a, err := nextSeqNo(ctx, tx, invoiceNoSeries, "ZZNR")
	if err != nil {
		t.Fatal(err)
	}
	b, err := nextSeqNo(ctx, tx, invoiceNoSeries, "ZZNR")
	if err != nil {
		t.Fatal(err)
	}
	if a != "ZZNR-0001" || b != "ZZNR-0002" {
		t.Fatalf("invoice series without stored rows: got %q then %q", a, b)
	}
}
