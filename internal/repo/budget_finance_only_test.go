package repo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/outbox"
)

func f64(v float64) *float64 { return &v }
func str(v string) *string   { return &v }

// Finance envelopes are read-only for every stored field; a repeat of the
// stored values is a no-op, and delete is always refused.
func TestFinanceEnvelopeIsReadOnly(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	dept := uniqueDept()
	id := insertFINEnvelope(t, pool, uuid.NewString(), monthOffset(0), "5000", dept, 1000, false)

	for name, call := range map[string]func() error{
		"allocated": func() error { _, e := p.UpdateBudget(ctx, id, nil, nil, f64(2000), nil, "u"); return e },
		"dept":      func() error { _, e := p.UpdateBudget(ctx, id, nil, nil, nil, str("OTHER"), "u"); return e },
		"period":    func() error { _, e := p.UpdateBudget(ctx, id, nil, str("2099-01"), nil, nil, "u"); return e },
		"code":      func() error { _, e := p.UpdateBudget(ctx, id, str("LOCAL-1"), nil, nil, nil, "u"); return e },
		"delete":    func() error { return p.DeleteBudget(ctx, id, "u") },
	} {
		err := call()
		if !errors.Is(err, ErrConflict) || err.Error() != "This budget comes from Finance; change it there." {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Repeating the stored values changes nothing and is allowed.
	if _, err := p.UpdateBudget(ctx, id, nil, nil, f64(1000), str(dept), "u"); err != nil {
		t.Fatalf("no-op update: %v", err)
	}
	var alloc float64
	if err := pool.QueryRow(ctx, `SELECT allocated FROM budgets WHERE id=$1`, id).Scan(&alloc); err != nil || alloc != 1000 {
		t.Fatalf("allocated = %v, %v", alloc, err)
	}
}

// A local envelope cannot drop below what is reserved or spent; an accepted
// edit writes old -> new into the audit row and emits the snapshot.
func TestLocalEnvelopeEditRules(t *testing.T) {
	pool, p := budgetControlPool(t)
	p.SetOutbox(outbox.NewStore(pool))
	ctx := context.Background()
	dept := uniqueDept()
	code := "LOC-" + uuid.NewString()[:8]
	b, err := p.CreateBudget(ctx, code, monthOffset(0), 1000, dept, "u")
	if err != nil {
		t.Fatal(err)
	}
	if err := reserve(t, pool, p, b.ID, "600"); err != nil {
		t.Fatal(err)
	}
	_, err = p.UpdateBudget(ctx, b.ID, nil, nil, f64(500), nil, "u")
	if !errors.Is(err, ErrUnprocessable) {
		t.Fatalf("below reserved: %v", err)
	}
	if _, err := p.UpdateBudget(ctx, b.ID, nil, nil, f64(600), nil, "u"); err != nil {
		t.Fatalf("exactly reserved should pass: %v", err)
	}
	snaps := func() (n int) {
		pool.QueryRow(ctx, `SELECT count(*) FROM procurement_event_outbox WHERE event_key = $1`, b.ID).Scan(&n)
		return
	}
	before := snaps()
	nd := uniqueDept()
	out, err := p.UpdateBudget(ctx, b.ID, nil, nil, f64(900), &nd, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if out.Allocated != 900 || out.Remaining != 300 || out.Dept != nd {
		t.Fatalf("out = %+v", out)
	}
	var detail string
	if err := pool.QueryRow(ctx, `SELECT detail FROM audit_entries WHERE target=$1 AND action='update' ORDER BY id DESC LIMIT 1`, b.ID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "allocated 600.00 -> 900.00") || !strings.Contains(detail, "dept "+dept+" -> "+nd) {
		t.Fatalf("audit detail = %q", detail)
	}
	if after := snaps(); after != before+1 {
		t.Fatalf("snapshots %d -> %d, want one more", before, after)
	}
	// Local envelopes can still be deleted at the repo layer (the switch gates the route).
	if err := p.DeleteBudget(ctx, b.ID, "u"); err != nil {
		t.Fatalf("delete local: %v", err)
	}
}
