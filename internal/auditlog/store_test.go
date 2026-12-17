package auditlog

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/migrate"
)

// Queued rows reach api_audit_logs by Close, with details stored as a JSON
// object (not a JSON string), user_id NULL or set, and a user_id that misses
// the auth_users foreign key losing only its own row.
func TestInsertIsBatchedAndFlushedOnClose(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run the audit batching test")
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

	marker := "/__audit_batch_probe/" + uuid.NewString()[:8]
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM api_audit_logs WHERE path = $1`, marker) })

	var uid int64
	email := "audit-probe-" + uuid.NewString()[:8] + "@example.test"
	if err := pool.QueryRow(ctx,
		`INSERT INTO auth_users (email, password_hash) VALUES ($1, 'x') RETURNING id`, email,
	).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM auth_users WHERE id = $1`, uid) })
	missing := int64(-42)

	s := NewStore(pool)
	before := time.Now().Add(-time.Second)
	for i := 0; i < 200; i++ {
		e := Entry{Method: "GET", Path: marker, StatusCode: 200, Action: "http.GET", Details: map[string]any{"i": i}}
		switch i {
		case 0:
			e.UserID = &uid
		case 1:
			e.UserID = &missing // violates the foreign key
		}
		if err := s.Insert(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}

	var n, withUser, objects int
	var oldest time.Time
	if err := pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE user_id = $2),
		       count(*) FILTER (WHERE jsonb_typeof(details) = 'object' AND details ? 'i'),
		       min(created_at)
		FROM api_audit_logs WHERE path = $1`, marker, uid,
	).Scan(&n, &withUser, &objects, &oldest); err != nil {
		t.Fatal(err)
	}
	if n != 199 || withUser != 1 || objects != 199 {
		t.Fatalf("rows=%d withUser=%d jsonObjects=%d; want 199 (the FK miss alone lost), 1, 199", n, withUser, objects)
	}
	if oldest.Before(before) {
		t.Fatalf("created_at %v predates the requests (%v)", oldest, before)
	}
}

func TestNilStoreIsInert(t *testing.T) {
	var s *Store
	if err := s.Insert(context.Background(), Entry{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := NewStore(nil).Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
