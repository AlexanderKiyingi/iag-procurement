package db

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// fakeRow / fakeQuerier capture the SQL CountBounded builds so the shape can be
// asserted without Postgres. The shape is the whole point: the bound has to be
// inside the subquery to bound any work.
//
// These satisfy pgx's own interfaces rather than locally-declared lookalikes.
// An earlier version of this file declared its own Row type, which made the
// double satisfy Querier while no real pgx type did — the tests passed and
// every call site would have failed to compile. The compile-time assertions in
// count.go are the real guard; this note is so nobody reintroduces the shortcut.
type fakeRow struct {
	value int
	err   error
}

var _ pgx.Row = fakeRow{}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) > 0 {
		if p, ok := dest[0].(*int); ok {
			*p = r.value
		}
	}
	return nil
}

var _ Querier = (*fakeQuerier)(nil)

type fakeQuerier struct {
	sql  string
	args []any
	row  fakeRow
}

func (q *fakeQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	q.sql, q.args = sql, args
	return q.row
}

func TestCountBoundedLimitsInsideTheSubquery(t *testing.T) {
	q := &fakeQuerier{row: fakeRow{value: 42}}
	if _, _, err := CountBounded(context.Background(), q, 500, "FROM invoices WHERE status = $1", "open"); err != nil {
		t.Fatalf("CountBounded: %v", err)
	}

	// `SELECT COUNT(*) ... LIMIT n` would limit the output rows — of which
	// there is always exactly one — and bound no work whatsoever. The LIMIT has
	// to apply to the rows being counted.
	inner := q.sql[strings.Index(q.sql, "(") : strings.LastIndex(q.sql, ")")+1]
	if !strings.Contains(inner, "LIMIT 500") {
		t.Errorf("LIMIT is not inside the counted subquery; SQL was:\n%s", q.sql)
	}
	if !strings.Contains(inner, "FROM invoices WHERE status = $1") {
		t.Errorf("predicate did not reach the subquery; SQL was:\n%s", q.sql)
	}
	if len(q.args) != 1 || q.args[0] != "open" {
		t.Errorf("args = %v, want the bind values passed through", q.args)
	}
}

func TestCountBoundedReportsWhenItHitTheCap(t *testing.T) {
	cases := []struct {
		name       string
		cap        int
		value      int
		wantCapped bool
	}{
		{"below the cap is exact", 100, 42, false},
		{"at the cap is a floor", 100, 100, true},
		{"above the cap is a floor", 100, 140, true},
		{"zero cap falls back to the default", 0, DefaultCountCap, true},
		{"negative cap falls back to the default", -5, 7, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := &fakeQuerier{row: fakeRow{value: tc.value}}
			total, capped, err := CountBounded(context.Background(), q, tc.cap, "FROM t")
			if err != nil {
				t.Fatalf("CountBounded: %v", err)
			}
			if total != tc.value {
				t.Errorf("total = %d, want %d", total, tc.value)
			}
			if capped != tc.wantCapped {
				t.Errorf("capped = %v, want %v — a floor rendered as an exact "+
					"count is worse than no count", capped, tc.wantCapped)
			}
		})
	}
}

func TestCountBoundedPropagatesErrors(t *testing.T) {
	sentinel := errors.New("connection reset")
	q := &fakeQuerier{row: fakeRow{err: sentinel}}
	_, _, err := CountBounded(context.Background(), q, 10, "FROM t")
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want it to wrap %v — a failed count must not "+
			"render as zero rows", err, sentinel)
	}
}
