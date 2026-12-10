package db

import (
	"context"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Read pools (replica reads)
//
// A read pool points at a streaming replica (Railway's HA read-only port, for
// example) so heavy reporting queries stop competing with writes on the
// primary. It is opt-in per service and per query: nothing routes to it unless
// the service hands this pool to a specific read path.
//
// Two rules make it safe:
//
//   - It runs no DDL. Many services attach an AfterConnect hook that issues
//     `CREATE SCHEMA IF NOT EXISTS`, which a hot standby rejects
//     ("cannot execute CREATE SCHEMA in a read-only transaction") on EVERY
//     new connection, so the pool never gets one. Build the read pool with
//     ConnectReader, never with the service's own primary NewPool.
//
//   - It is read-only even when it points at the primary. The startup
//     parameter default_transaction_read_only=on makes a misrouted write fail
//     with SQLSTATE 25006 instead of quietly succeeding — so pointing
//     READ_DATABASE_URL at the primary in development exercises the same
//     guarantee the replica will enforce in production.
//
// Replicas are asynchronous. Never serve a read that must reflect the caller's
// own just-committed write from this pool (save-then-refetch screens), and
// never use it for outbox relays, SKIP LOCKED queues, advisory locks or
// migrations — all of which need the primary.

// ReaderConfigFromEnv builds the read-pool Config from READ_DATABASE_URL and
// reports whether one is configured. Pool tuning reuses the DB_* variables of
// ConfigFromEnv, with READ_DB_MAX_CONNS / READ_DB_MIN_CONNS overriding the
// size (the reader sees different traffic from the primary pool).
//
// When ok is false the service has no replica and should read from its
// primary pool; see ReadPool.
func ReaderConfigFromEnv(searchPath string) (cfg Config, ok bool) {
	url := strings.TrimSpace(os.Getenv("READ_DATABASE_URL"))
	if url == "" {
		return Config{}, false
	}
	cfg = ConfigFromEnv(searchPath)
	cfg.URL = url
	if v, ok := intEnv("READ_DB_MAX_CONNS"); ok {
		cfg.MaxConns = int32(v)
	}
	if v, ok := intEnv("READ_DB_MIN_CONNS"); ok {
		cfg.MinConns = int32(v)
	}
	return cfg, true
}

// BuildReaderPoolConfig is BuildPoolConfig plus the read-only guard, with no
// AfterConnect hook. Exported so the guard is testable without a database.
func BuildReaderPoolConfig(cfg Config) (*pgxpool.Config, error) {
	poolCfg, err := BuildPoolConfig(cfg)
	if err != nil {
		return nil, err
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	poolCfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	poolCfg.AfterConnect = nil
	return poolCfg, nil
}

// ConnectReader opens and pings a read pool. Returns (nil, nil) when
// READ_DATABASE_URL is unset, so a service can always call it and fall back:
//
//	reader, err := db.ConnectReader(ctx, "mes, public")
//	if err != nil { return err }          // configured but unreachable: fail boot
//	if reader != nil { defer reader.Close() }
//	reports := store.New(db.ReadPool(primary, reader))
//
// A configured-but-unreachable replica fails boot rather than silently
// falling back, so a wrong READ_DATABASE_URL is seen at deploy time.
func ConnectReader(ctx context.Context, searchPath string) (*pgxpool.Pool, error) {
	cfg, ok := ReaderConfigFromEnv(searchPath)
	if !ok {
		return nil, nil
	}
	poolCfg, err := BuildReaderPoolConfig(cfg)
	if err != nil {
		return nil, err
	}
	return connectAndPing(ctx, poolCfg, cfg)
}

// ReadPool returns reader when one is configured, otherwise primary. It is the
// single place a service decides where a replica-safe read goes.
func ReadPool(primary, reader *pgxpool.Pool) *pgxpool.Pool {
	if reader != nil {
		return reader
	}
	return primary
}
