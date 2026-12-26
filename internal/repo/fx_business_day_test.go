package repo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A rate saved for today's date in Kampala is found straight away, also in
// the 00:00–03:00 EAT window when the UTC date is still yesterday. Lookups used
// the UTC date, so such a rate stayed invisible until 03:00.
func TestFXRateForTodayIsFoundBeforeThreeAM(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()
	// 01:30 on 27 December in Kampala; still 26 December in UTC.
	now := time.Date(2026, 12, 26, 22, 30, 0, 0, time.UTC)
	fxNow = func() time.Time { return now }
	t.Cleanup(func() { fxNow = time.Now })

	cur := "Y" + strings.ToUpper(uuid.NewString()[:2]) // a currency no other test rates
	// What the handler passes for asOfDate "2026-12-27".
	day, _ := time.Parse("2006-01-02", "2026-12-27")
	if err := p.UpsertFXRate(ctx, cur, "", 3700, day); err != nil {
		t.Fatalf("save: %v", err)
	}
	t.Cleanup(func() { _ = p.DeleteFXRate(ctx, cur, "", day) })
	rate, ok, err := p.LookupFXRateToBase(ctx, cur)
	if err != nil || !ok || rate != 3700 {
		t.Fatalf("lookup at 01:30 EAT: rate=%v ok=%v err=%v, want 3700 found", rate, ok, err)
	}
	if r, ok, err := fxRateToBaseQ(ctx, p.pool, cur); err != nil || !ok || r != 3700 {
		t.Fatalf("PO total lookup at 01:30 EAT: rate=%v ok=%v err=%v, want 3700 found", r, ok, err)
	}

	// A rate saved with no date takes today's Kampala date, not UTC's.
	cur2 := "Y" + strings.ToUpper(uuid.NewString()[:2])
	if err := p.UpsertFXRate(ctx, cur2, "", 4100, time.Time{}); err != nil {
		t.Fatalf("save without date: %v", err)
	}
	t.Cleanup(func() { _ = p.DeleteFXRate(ctx, cur2, "", day) })
	var got string
	if err := p.pool.QueryRow(ctx, `SELECT to_char(as_of_date, 'YYYY-MM-DD') FROM fx_rates WHERE currency = $1`, cur2).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "2026-12-27" {
		t.Fatalf("undated rate saved under %s, want the Kampala date 2026-12-27", got)
	}
}
