package repo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Requires TEST_DATABASE_URL; skipped otherwise.
func TestRecordClientEvent(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	actor := "user-" + uuid.NewString() + "@iag"
	ev := ClientEvent{Action: "client.legacy_disabled", Target: "PUT /api/settings/theme", Detail: "no legacy ERP"}

	ok, err := p.RecordClientEvent(ctx, actor, ev)
	if err != nil || !ok {
		t.Fatalf("first record: ok=%v err=%v", ok, err)
	}
	// The same event again inside the window is merged.
	ok, err = p.RecordClientEvent(ctx, actor, ev)
	if err != nil || ok {
		t.Fatalf("repeat: ok=%v err=%v, want merged", ok, err)
	}
	// A different target is its own entry.
	ev2 := ev
	ev2.Target = "PUT /api/settings/layout"
	if ok, err = p.RecordClientEvent(ctx, actor, ev2); err != nil || !ok {
		t.Fatalf("second target: ok=%v err=%v", ok, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_entries WHERE username = $1`, actor).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}

	// It shows up where the Audit log page reads.
	rows, err := p.ListAudit(ctx, 10, 0, actor)
	if err != nil || len(rows) != 2 || rows[0].Action != "client.legacy_disabled" {
		t.Fatalf("ListAudit: %v %+v", err, rows)
	}

	// Foreign actions and empty targets are refused; long fields are clipped.
	if _, err := p.RecordClientEvent(ctx, actor, ClientEvent{Action: "po.approved", Target: "PO-1"}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("foreign action: %v", err)
	}
	if _, err := p.RecordClientEvent(ctx, actor, ClientEvent{Action: "client.save_failed", Target: " "}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("empty target: %v", err)
	}
	long := ClientEvent{Action: "client.save_failed", Target: strings.Repeat("é", 300), Detail: strings.Repeat("x", 5000)}
	if ok, err := p.RecordClientEvent(ctx, actor, long); err != nil || !ok {
		t.Fatalf("long: ok=%v err=%v", ok, err)
	}
	var target, detail string
	if err := pool.QueryRow(ctx, `SELECT target, detail FROM audit_entries WHERE username = $1 AND action = 'client.save_failed'`, actor).Scan(&target, &detail); err != nil {
		t.Fatal(err)
	}
	if len(target) > clientEventTargetMax || len(detail) != clientEventDetailMax || !strings.HasPrefix(target, "é") {
		t.Fatalf("clipped to %d / %d bytes", len(target), len(detail))
	}
}
