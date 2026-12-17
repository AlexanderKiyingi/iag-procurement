package db

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestReaderConfigAbsentWithoutReadURL(t *testing.T) {
	t.Setenv("READ_DATABASE_URL", "")
	t.Setenv("DATABASE_URL", "postgres://u:p@primary:5432/db")
	if _, ok := ReaderConfigFromEnv("mes, public"); ok {
		t.Fatal("reader configured although READ_DATABASE_URL is empty")
	}
	p, err := ConnectReader(context.Background(), "mes, public")
	if err != nil || p != nil {
		t.Fatalf("ConnectReader without READ_DATABASE_URL = (%v, %v), want (nil, nil)", p, err)
	}
}

func TestReaderConfigUsesReadURLAndReaderSizing(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://u:p@primary:5432/db")
	t.Setenv("READ_DATABASE_URL", "postgres://u:p@replica:5433/db")
	t.Setenv("DB_MAX_CONNS", "10")
	t.Setenv("READ_DB_MAX_CONNS", "4")
	cfg, ok := ReaderConfigFromEnv("mes, public")
	if !ok {
		t.Fatal("reader not configured")
	}
	if cfg.URL != "postgres://u:p@replica:5433/db" {
		t.Fatalf("URL = %q, want the replica", cfg.URL)
	}
	if cfg.MaxConns != 4 {
		t.Fatalf("MaxConns = %d, want READ_DB_MAX_CONNS", cfg.MaxConns)
	}
	if cfg.SearchPath != "mes, public" {
		t.Fatalf("SearchPath = %q", cfg.SearchPath)
	}
}

func TestReaderPoolIsReadOnlyAndRunsNoHook(t *testing.T) {
	pc, err := BuildReaderPoolConfig(Config{URL: "postgres://u:p@replica:5433/db", SearchPath: "mes, public"})
	if err != nil {
		t.Fatal(err)
	}
	if got := pc.ConnConfig.RuntimeParams["default_transaction_read_only"]; got != "on" {
		t.Fatalf("default_transaction_read_only = %q, want on", got)
	}
	if got := pc.ConnConfig.RuntimeParams["search_path"]; got != "mes, public" {
		t.Fatalf("search_path = %q", got)
	}
	if pc.AfterConnect != nil {
		t.Fatal("reader pool has an AfterConnect hook; a standby rejects DDL on every connection")
	}
}

func TestReadPoolFallsBackToPrimary(t *testing.T) {
	primary, reader := &pgxpool.Pool{}, &pgxpool.Pool{}
	if ReadPool(primary, nil) != primary {
		t.Fatal("no reader: want primary")
	}
	if ReadPool(primary, reader) != reader {
		t.Fatal("reader configured: want reader")
	}
}

// Live check, run with PLATFORM_TEST_DATABASE_URL pointing at any Postgres
// (the primary is fine — the guard must hold there too).
func TestReaderRefusesWritesLive(t *testing.T) {
	url := os.Getenv("PLATFORM_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PLATFORM_TEST_DATABASE_URL not set")
	}
	t.Setenv("READ_DATABASE_URL", url)
	ctx := context.Background()
	r, err := ConnectReader(ctx, "public")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	var one int
	if err := r.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("read through reader failed: %v", err)
	}
	for _, stmt := range []string{
		"CREATE SCHEMA IF NOT EXISTS reader_probe",
		"CREATE TEMP TABLE reader_probe (x int)",
	} {
		_, err := r.Exec(ctx, stmt)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "25006" {
			t.Fatalf("%s: err = %v, want SQLSTATE 25006 read_only_sql_transaction", stmt, err)
		}
	}
}
