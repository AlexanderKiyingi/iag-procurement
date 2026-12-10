package db

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fakeCopier struct {
	mu      sync.Mutex
	batches [][][]any
	err     error
	block   chan struct{}        // when set, CopyFrom waits on it
	reject  func(row []any) bool // a matching row makes the server refuse the whole COPY
	calls   int
}

func (f *fakeCopier) CopyFrom(ctx context.Context, _ pgx.Identifier, _ []string, src pgx.CopyFromSource) (int64, error) {
	if f.block != nil {
		<-f.block
	}
	var rows [][]any
	for src.Next() {
		v, err := src.Values()
		if err != nil {
			return 0, err
		}
		rows = append(rows, append([]any(nil), v...))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	if f.reject != nil {
		for _, r := range rows {
			if f.reject(r) {
				return 0, &pgconn.PgError{Code: "23503", Message: "fk violation"}
			}
		}
	}
	f.batches = append(f.batches, rows)
	return int64(len(rows)), nil
}

func (f *fakeCopier) rowCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, b := range f.batches {
		n += len(b)
	}
	return n
}

func TestBatchWriterFlushesAtMaxBatch(t *testing.T) {
	f := &fakeCopier{}
	w := NewBatchWriter(f, BatchConfig{Table: pgx.Identifier{"t"}, Columns: []string{"a"}, MaxBatch: 3, FlushInterval: time.Hour})
	for i := 0; i < 3; i++ {
		w.Add(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.rowCount() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.rowCount() != 3 {
		t.Fatalf("rows written = %d before the interval, want 3 (MaxBatch)", f.rowCount())
	}
	_ = w.Close(context.Background())
}

func TestBatchWriterFlushesOnInterval(t *testing.T) {
	f := &fakeCopier{}
	w := NewBatchWriter(f, BatchConfig{Table: pgx.Identifier{"t"}, Columns: []string{"a"}, FlushInterval: 20 * time.Millisecond})
	w.Add(1)
	deadline := time.Now().Add(2 * time.Second)
	for f.rowCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.rowCount() != 1 {
		t.Fatal("a lone row was never flushed by the interval")
	}
	_ = w.Close(context.Background())
}

func TestBatchWriterCloseFlushesEverythingQueued(t *testing.T) {
	f := &fakeCopier{}
	w := NewBatchWriter(f, BatchConfig{Table: pgx.Identifier{"t"}, Columns: []string{"a"}, MaxBatch: 7, FlushInterval: time.Hour})
	for i := 0; i < 100; i++ {
		if !w.Add(i) {
			t.Fatalf("row %d dropped with a large queue", i)
		}
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.rowCount() != 100 || w.Written() != 100 {
		t.Fatalf("after Close: copied %d, Written %d, want 100", f.rowCount(), w.Written())
	}
	if w.Add(1) {
		t.Fatal("Add accepted a row after Close")
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatal("second Close:", err)
	}
}

func TestBatchWriterDropsWhenFullInsteadOfBlocking(t *testing.T) {
	f := &fakeCopier{block: make(chan struct{})}
	w := NewBatchWriter(f, BatchConfig{Table: pgx.Identifier{"t"}, Columns: []string{"a"}, MaxBatch: 1, QueueSize: 2, FlushInterval: time.Hour})
	// First row is taken by the flusher, which then blocks in CopyFrom; the
	// next two fill the queue; everything after must drop without blocking.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			w.Add(i)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Add blocked on a full queue")
	}
	if w.Dropped() == 0 {
		t.Fatal("no rows counted as dropped")
	}
	close(f.block)
	_ = w.Close(context.Background())
}

func TestBatchWriterCountsFailedBatches(t *testing.T) {
	boom := errors.New("boom")
	f := &fakeCopier{err: boom}
	var gotErr error
	var gotRows int
	w := NewBatchWriter(f, BatchConfig{Table: pgx.Identifier{"t"}, Columns: []string{"a"}, FlushInterval: time.Hour,
		OnError: func(err error, rows int) { gotErr, gotRows = err, rows }})
	w.Add(1)
	w.Add(2)
	_ = w.Close(context.Background())
	if !errors.Is(gotErr, boom) || gotRows != 2 || w.Failed() != 2 {
		t.Fatalf("OnError(%v, %d), Failed=%d; want boom, 2, 2", gotErr, gotRows, w.Failed())
	}
}

func TestBatchWriterServerRejectionLosesOnlyTheBadRow(t *testing.T) {
	f := &fakeCopier{reject: func(r []any) bool { return r[0] == 3 }}
	var lost int
	w := NewBatchWriter(f, BatchConfig{Table: pgx.Identifier{"t"}, Columns: []string{"a"}, FlushInterval: time.Hour,
		OnError: func(_ error, rows int) { lost = rows }})
	for i := 1; i <= 5; i++ {
		w.Add(i)
	}
	_ = w.Close(context.Background())
	if f.rowCount() != 4 || w.Written() != 4 || w.Failed() != 1 || lost != 1 {
		t.Fatalf("copied=%d written=%d failed=%d lost=%d; want 4,4,1,1", f.rowCount(), w.Written(), w.Failed(), lost)
	}
}

func TestBatchWriterConnectionErrorDoesNotRetryRowByRow(t *testing.T) {
	f := &fakeCopier{err: errors.New("connection refused")}
	w := NewBatchWriter(f, BatchConfig{Table: pgx.Identifier{"t"}, Columns: []string{"a"}, FlushInterval: time.Hour})
	for i := 0; i < 50; i++ {
		w.Add(i)
	}
	_ = w.Close(context.Background())
	if f.calls != 1 || w.Failed() != 50 {
		t.Fatalf("calls=%d failed=%d; want one attempt and 50 lost", f.calls, w.Failed())
	}
}

func TestNilBatchWriterIsInert(t *testing.T) {
	var w *BatchWriter
	if w.Add(1) {
		t.Fatal("nil writer accepted a row")
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Live: rows land in a real table with the column types the audit tables use.
func TestBatchWriterLive(t *testing.T) {
	url := os.Getenv("PLATFORM_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PLATFORM_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS batch_probe_audit;
		CREATE TABLE batch_probe_audit (
			id BIGSERIAL PRIMARY KEY, logged_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			method TEXT NOT NULL, path TEXT NOT NULL, status_code INT NOT NULL DEFAULT 0,
			user_name TEXT NOT NULL DEFAULT '', duration_ms INT NOT NULL DEFAULT 0,
			client_ip TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, `DROP TABLE IF EXISTS batch_probe_audit`)

	w := NewBatchWriter(pool, BatchConfig{
		Table:   pgx.Identifier{"batch_probe_audit"},
		Columns: []string{"logged_at", "method", "path", "status_code", "user_name", "duration_ms", "client_ip"},
	})
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	for i := 0; i < 1200; i++ {
		w.Add(at, "GET", "/x", int32(200), "u", int32(i), "10.0.0.1")
	}
	if err := w.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	var first time.Time
	if err := pool.QueryRow(ctx, `SELECT count(*), min(logged_at) FROM batch_probe_audit`).Scan(&n, &first); err != nil {
		t.Fatal(err)
	}
	if n != 1200 || !first.Equal(at) {
		t.Fatalf("count=%d min(logged_at)=%v; want 1200 and %v (the request time, not the flush time)", n, first, at)
	}
}

// Live: a foreign-key miss in one row loses that row only.
func TestBatchWriterForeignKeyMissLive(t *testing.T) {
	url := os.Getenv("PLATFORM_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PLATFORM_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS batch_probe_child, batch_probe_parent;
		CREATE TABLE batch_probe_parent (id BIGINT PRIMARY KEY);
		INSERT INTO batch_probe_parent VALUES (1);
		CREATE TABLE batch_probe_child (user_id BIGINT REFERENCES batch_probe_parent (id), details JSONB NOT NULL DEFAULT '{}')`); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, `DROP TABLE IF EXISTS batch_probe_child, batch_probe_parent`)

	w := NewBatchWriter(pool, BatchConfig{Table: pgx.Identifier{"batch_probe_child"}, Columns: []string{"user_id", "details"}})
	one, missing := int64(1), int64(999)
	w.Add(&one, []byte(`{"k":"a"}`))
	w.Add(&missing, []byte(`{"k":"b"}`))
	w.Add((*int64)(nil), []byte(`{"k":"c"}`))
	if err := w.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	var keys string
	if err := pool.QueryRow(ctx, `SELECT count(*), string_agg(details->>'k', '' ORDER BY details->>'k') FROM batch_probe_child`).Scan(&n, &keys); err != nil {
		t.Fatal(err)
	}
	if n != 2 || keys != "ac" || w.Failed() != 1 {
		t.Fatalf("rows=%d keys=%q failed=%d; want 2, \"ac\", 1", n, keys, w.Failed())
	}
}
