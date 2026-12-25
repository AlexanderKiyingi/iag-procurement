package repo

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/migrate"
	appmigrations "iag-procurement/backend/migrations"
)

// Database-backed coverage for document numbers: the service mints them on
// create, and migration 052 backfills rows from before 031. Requires
// TEST_DATABASE_URL.

var (
	// Minted on create: in order, PR-2027-0001.
	prNo = regexp.MustCompile(`^PR-\d{4}-\d{4,6}$`)
	// Backfilled by migration 052 for rows from before 031: random hex.
	prOld  = regexp.MustCompile(`^PR-\d{4}-[0-9a-f]{8}$`)
	poOld  = regexp.MustCompile(`^PO-\d{4}-[0-9a-f]{8}$`)
	rfqOld = regexp.MustCompile(`^RFQ-[0-9a-f]{8}$`)
)

func TestRequisitionNumbersAreMintedAndDistinct(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the document number tests")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	p := NewProcurement(pool)
	user := "numbers-" + uuid.NewString()
	budget, err := p.CreateBudget(ctx, "BN-"+uuid.NewString(), "FYTEST", 500_000_000, "Ops", user)
	if err != nil {
		t.Fatalf("budget: %v", err)
	}
	a, err := p.CreateRequisition(ctx, "Numbers A", "Ops", user, "Medium", "", nil, 100, "UGX", budget.ID, "", user)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	b, err := p.CreateRequisition(ctx, "Numbers B", "Ops", user, "Medium", "", nil, 100, "UGX", budget.ID, "", user)
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if !prNo.MatchString(a.DocNo) || !prNo.MatchString(b.DocNo) {
		t.Fatalf("numbers %q, %q do not match PR-YYYY-xxxxxxxx", a.DocNo, b.DocNo)
	}
	if a.DocNo == b.DocNo {
		t.Fatalf("two creates got the same number %q", a.DocNo)
	}
	var stored string
	if err := pool.QueryRow(ctx, `SELECT doc_no FROM requisitions WHERE id = $1`, a.ID).Scan(&stored); err != nil || stored != a.DocNo {
		t.Fatalf("stored doc_no %q (%v), returned %q", stored, err, a.DocNo)
	}
}

// Rows from before 031 have doc_no NULL. 052 gives each one a number in the
// series the service uses, with the row's own created year, and leaves rows
// that already had a number alone.
func TestBackfillNumbersOldRows(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the document number tests")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	tag := uuid.NewString()[:8]
	var vendorID string
	if err := pool.QueryRow(ctx, `INSERT INTO vendors (name) VALUES ($1) RETURNING id::text`, "Backfill vendor "+tag).Scan(&vendorID); err != nil {
		t.Fatalf("vendor: %v", err)
	}
	// Legacy rows: no doc_no, as 031 left them.
	var oldReq, oldReq2, oldPO, oldRFQ, keptReq string
	if err := pool.QueryRow(ctx, `INSERT INTO requisitions (title, dept, requester, priority, status, created_at, total, currency)
		VALUES ($1, 'Ops', 'legacy', 'Medium', 'Approved', '2025-03-01', 10, 'UGX') RETURNING id::text`, "Legacy A "+tag).Scan(&oldReq); err != nil {
		t.Fatalf("legacy requisition: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO requisitions (title, dept, requester, priority, status, created_at, total, currency)
		VALUES ($1, 'Ops', 'legacy', 'Medium', 'Approved', '2026-02-01', 10, 'UGX') RETURNING id::text`, "Legacy B "+tag).Scan(&oldReq2); err != nil {
		t.Fatalf("legacy requisition 2: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO purchase_orders (vendor_id, title, total, currency, status, created_at)
		VALUES ($1, $2, 10, 'UGX', 'Draft', '2025-04-01') RETURNING id::text`, vendorID, "Legacy PO "+tag).Scan(&oldPO); err != nil {
		t.Fatalf("legacy po: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO rfqs (title, status, created_at)
		VALUES ($1, 'Open', '2025-05-01') RETURNING id::text`, "Legacy RFQ "+tag).Scan(&oldRFQ); err != nil {
		t.Fatalf("legacy rfq: %v", err)
	}
	// A row that already carries a number must keep it.
	kept := "PR-2026-" + tag
	if err := pool.QueryRow(ctx, `INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency)
		VALUES ($1, $2, 'Ops', 'legacy', 'Medium', 'Approved', '2026-01-01', 10, 'UGX') RETURNING id::text`, kept, "Kept "+tag).Scan(&keptReq); err != nil {
		t.Fatalf("numbered requisition: %v", err)
	}

	body, err := appmigrations.Files.ReadFile("052_backfill_document_numbers.sql")
	if err != nil {
		t.Fatalf("read 052: %v", err)
	}
	if _, err := pool.Exec(ctx, string(body)); err != nil {
		t.Fatalf("run 052: %v", err)
	}

	docNo := func(table, id string) string {
		t.Helper()
		var v *string
		if err := pool.QueryRow(ctx, `SELECT doc_no FROM `+table+` WHERE id = $1`, id).Scan(&v); err != nil {
			t.Fatalf("%s doc_no: %v", table, err)
		}
		if v == nil {
			return ""
		}
		return *v
	}
	r1, r2 := docNo("requisitions", oldReq), docNo("requisitions", oldReq2)
	if !prOld.MatchString(r1) || !strings.HasPrefix(r1, "PR-2025-") {
		t.Errorf("legacy requisition got %q, want PR-2025-xxxxxxxx", r1)
	}
	if !prOld.MatchString(r2) || !strings.HasPrefix(r2, "PR-2026-") {
		t.Errorf("legacy requisition 2 got %q, want PR-2026-xxxxxxxx", r2)
	}
	if r1 == r2 {
		t.Errorf("two legacy rows got the same number %q", r1)
	}
	if po := docNo("purchase_orders", oldPO); !poOld.MatchString(po) || !strings.HasPrefix(po, "PO-2025-") {
		t.Errorf("legacy PO got %q, want PO-2025-xxxxxxxx", po)
	}
	if rfq := docNo("rfqs", oldRFQ); !rfqOld.MatchString(rfq) {
		t.Errorf("legacy RFQ got %q, want RFQ-xxxxxxxx", rfq)
	}
	if got := docNo("requisitions", keptReq); got != kept {
		t.Errorf("an existing number was changed: %q -> %q", kept, got)
	}

	// Re-running is a no-op: numbers already issued are never reissued.
	if _, err := pool.Exec(ctx, string(body)); err != nil {
		t.Fatalf("re-run 052: %v", err)
	}
	if again := docNo("requisitions", oldReq); again != r1 {
		t.Errorf("re-run renumbered a row: %q -> %q", r1, again)
	}
	var nulls int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM requisitions WHERE doc_no IS NULL) +
		(SELECT count(*) FROM purchase_orders WHERE doc_no IS NULL) +
		(SELECT count(*) FROM rfqs WHERE doc_no IS NULL)`).Scan(&nulls); err != nil {
		t.Fatalf("count nulls: %v", err)
	}
	if nulls != 0 {
		t.Errorf("%d rows still have no number", nulls)
	}
}
