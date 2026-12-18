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
)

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
	shape := regexp.MustCompile(`^PR-\d{4}-[0-9a-f]{8}$`)
	for _, c := range cases {
		got := newDocNoFor(docKindRequisition, c.at)
		if !strings.HasPrefix(got, c.want) || !shape.MatchString(got) {
			t.Errorf("%s: newDocNoFor(%s) = %q, want prefix %q and shape PR-YYYY-xxxxxxxx", c.name, c.at.Format(time.RFC3339), got, c.want)
		}
	}
	if got := newDocNoFor(docKindPurchaseOrder, time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC)); !strings.HasPrefix(got, "PO-2027-") {
		t.Errorf("PO at the year boundary = %q, want PO-2027-…", got)
	}
	if a, b := newDocNoFor("PR", time.Now()), newDocNoFor("PR", time.Now()); a == b {
		t.Errorf("two numbers in a row were equal: %q", a)
	}
}

// No call site may write a year into a document number prefix again: every
// year-stamped number goes through newDocNoFor.
func TestNoHardcodedYearInDocNumbers(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	literal := regexp.MustCompile(`newDocNo\("[^"]*\d{4}[^"]*"\)`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range literal.FindAll(src, -1) {
			t.Errorf("%s: %s hardcodes a year; use newDocNoFor(kind, date)", f, m)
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
