package consumer

import (
	"strconv"
	"testing"

	"github.com/google/uuid"
)

// The control event Finance publishes is mirrored, replays are dropped, and a
// malformed one is marked processed rather than retried forever.
func TestFinanceBudgetControlEvent(t *testing.T) {
	ctx, pool, p, _ := fleetFuelHarness(t)
	c := NewFinance(FinanceConfig{}, p)
	dept := "D" + uuid.NewString()[:7]
	ev := func(id, level string, version int) []byte {
		return []byte(`{"type":"finance.budget.control_changed","id":"` + id + `","data":{"entityId":"e-` + dept +
			`","costCenterCode":"` + dept + `","accountCode":"","level":"` + level + `","tolerancePct":"5","toleranceAmount":"1000.00","version":` +
			strconv.Itoa(version) + `}}`)
	}
	read := func() (level, tol string) {
		_ = pool.QueryRow(ctx, `SELECT level, tolerance_amount::text FROM budget_controls WHERE dept = $1`, dept).Scan(&level, &tol)
		return
	}
	if err := c.handle(ctx, ev(uuid.NewString(), "hard", 2)); err != nil {
		t.Fatal(err)
	}
	if l, tol := read(); l != "hard" || tol != "1000.00" {
		t.Fatalf("mirrored %s %s", l, tol)
	}
	// Older version: ignored, no error.
	if err := c.handle(ctx, ev(uuid.NewString(), "off", 1)); err != nil {
		t.Fatal(err)
	}
	if l, _ := read(); l != "hard" {
		t.Fatalf("stale applied: %s", l)
	}
	// Unknown level: dropped, no error.
	bad := uuid.NewString()
	if err := c.handle(ctx, ev(bad, "maybe", 3)); err != nil {
		t.Fatal(err)
	}
	if done, _ := p.IsEventProcessed(ctx, bad); !done {
		t.Fatal("malformed event not marked processed")
	}
}
