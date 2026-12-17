package db

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// BatchWriter buffers rows in memory and writes them with one COPY per batch.
//
// It exists for append-only, high-rate, loss-tolerant tables — the per-request
// API audit tables above all. Those took one INSERT (one round trip, one
// commit, one WAL flush) per HTTP request, GETs included, on the request path.
// That makes every "read" request a write on the primary, which is what stops a
// read replica from taking load off it. Batching keeps every row but turns N
// commits into one per FlushInterval, and takes the write off the request path.
//
// Trade-offs, chosen deliberately for audit-style data:
//
//   - Add never blocks. When the queue is full the row is dropped and counted
//     (Dropped), so a slow or unavailable database cannot stall request
//     handling.
//   - A batch the server rejects is retried row by row, so one bad row (say a
//     foreign-key miss) loses only itself. Any other failure (timeout, lost
//     connection) drops the batch rather than retrying forever and growing
//     memory. Lost rows are counted in Failed and reported to OnError.
//   - Rows still queued when the process dies without Close are lost — at most
//     one FlushInterval's worth. Call Close on shutdown.
//
// Do NOT use it for anything that must commit with the business write it
// describes (outbox rows, ledger entries): it is outside every transaction.
type BatchWriter struct {
	dst     copier
	cfg     BatchConfig
	ch      chan []any
	closing chan struct{}
	done    chan struct{}
	once    sync.Once

	dropped atomic.Int64
	failed  atomic.Int64
	written atomic.Int64
}

// copier is the slice of *pgxpool.Pool the writer needs; tests substitute it.
type copier interface {
	CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error)
}

// BatchConfig configures a BatchWriter. Zero values take the defaults noted.
type BatchConfig struct {
	// Table is the destination, resolved through the pool's search_path when
	// unqualified, e.g. pgx.Identifier{"mes_api_audit"}.
	Table pgx.Identifier
	// Columns names the columns each row supplies, in order.
	Columns []string
	// FlushInterval bounds how long a row waits. Default 1s.
	FlushInterval time.Duration
	// MaxBatch flushes early once this many rows are buffered. Default 500.
	MaxBatch int
	// QueueSize caps rows waiting to be batched; beyond it Add drops. Default 10000.
	QueueSize int
	// FlushTimeout bounds a single COPY. Default 10s.
	FlushTimeout time.Duration
	// OnError, when set, is told about each failed COPY and how many rows it lost.
	OnError func(err error, rows int)
}

// NewBatchWriter starts the background flusher. dst is normally the service's
// PRIMARY *pgxpool.Pool.
func NewBatchWriter(dst copier, cfg BatchConfig) *BatchWriter {
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = time.Second
	}
	if cfg.MaxBatch <= 0 {
		cfg.MaxBatch = 500
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 10000
	}
	if cfg.FlushTimeout <= 0 {
		cfg.FlushTimeout = 10 * time.Second
	}
	w := &BatchWriter{
		dst:     dst,
		cfg:     cfg,
		ch:      make(chan []any, cfg.QueueSize),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
	}
	go w.run()
	return w
}

// Add queues one row without blocking. It reports false when the row was
// dropped (queue full, or the writer is closing). A nil writer drops silently,
// which keeps "audit disabled" call sites free of nil checks.
func (w *BatchWriter) Add(row ...any) bool {
	if w == nil {
		return false
	}
	select {
	case <-w.closing:
		w.dropped.Add(1)
		return false
	default:
	}
	select {
	case w.ch <- row:
		return true
	default:
		w.dropped.Add(1)
		return false
	}
}

// Close stops accepting rows, flushes what is queued, and waits for the
// flusher until ctx is done. Safe to call more than once.
func (w *BatchWriter) Close(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.once.Do(func() { close(w.closing) })
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Dropped counts rows refused by Add (queue full or closing).
func (w *BatchWriter) Dropped() int64 { return w.dropped.Load() }

// Failed counts rows lost to failed COPYs.
func (w *BatchWriter) Failed() int64 { return w.failed.Load() }

// Written counts rows the database accepted.
func (w *BatchWriter) Written() int64 { return w.written.Load() }

func (w *BatchWriter) run() {
	defer close(w.done)
	ticker := time.NewTicker(w.cfg.FlushInterval)
	defer ticker.Stop()

	buf := make([][]any, 0, w.cfg.MaxBatch)
	for {
		select {
		case row := <-w.ch:
			buf = append(buf, row)
			if len(buf) >= w.cfg.MaxBatch {
				buf = w.flush(buf)
			}
		case <-ticker.C:
			buf = w.flush(buf)
		case <-w.closing:
			// Drain what was queued before Close; Add refuses new rows now.
		drain:
			for {
				select {
				case row := <-w.ch:
					buf = append(buf, row)
					if len(buf) >= w.cfg.MaxBatch {
						buf = w.flush(buf)
					}
				default:
					break drain
				}
			}
			w.flush(buf)
			return
		}
	}
}

func (w *BatchWriter) flush(buf [][]any) [][]any {
	if len(buf) == 0 {
		return buf
	}
	// Not the request context: the request that produced a row is long gone,
	// and its cancellation must not lose the row.
	ctx, cancel := context.WithTimeout(context.Background(), w.cfg.FlushTimeout)
	defer cancel()
	n, err := w.dst.CopyFrom(ctx, w.cfg.Table, w.cfg.Columns, pgx.CopyFromRows(buf))
	if err == nil {
		w.written.Add(n)
		return buf[:0]
	}
	// COPY is all-or-nothing, so one row the server rejects (a foreign key, a
	// NOT NULL) would take its whole batch with it, where the INSERT-per-row
	// it replaces lost only that row. When the SERVER refused the data, retry
	// row by row so only the offending rows are lost. Anything else (timeout,
	// lost connection) drops the batch: retrying hundreds of rows one at a
	// time against an unreachable database would only stall the flusher.
	var pgErr *pgconn.PgError
	if len(buf) > 1 && errors.As(err, &pgErr) {
		lost := 0
		for _, row := range buf {
			rctx, rcancel := context.WithTimeout(context.Background(), w.cfg.FlushTimeout)
			_, rerr := w.dst.CopyFrom(rctx, w.cfg.Table, w.cfg.Columns, pgx.CopyFromRows([][]any{row}))
			rcancel()
			if rerr != nil {
				lost++
				continue
			}
			w.written.Add(1)
		}
		if lost == 0 {
			return buf[:0]
		}
		w.failed.Add(int64(lost))
		if w.cfg.OnError != nil {
			w.cfg.OnError(err, lost)
		}
		return buf[:0]
	}
	w.failed.Add(int64(len(buf)))
	if w.cfg.OnError != nil {
		w.cfg.OnError(err, len(buf))
	}
	return buf[:0]
}
