package auditlog

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	platformdb "github.com/alvor-technologies/iag-platform-go/db"
)

// Store reads and writes api_audit_logs.
//
// Writes are batched: RequestAudit records a row for every request, GETs
// included, and an INSERT per request made every read a commit on the primary
// (and put it on the request path). Insert now queues the row and a
// BatchWriter COPYs the queue once a second; Close flushes on shutdown. A row
// the database rejects (user_id has a foreign key to auth_users) loses only
// itself — the writer retries a rejected batch row by row. Up to one second of
// rows can be lost on a crash.
type Store struct {
	pool   *pgxpool.Pool
	writer *platformdb.BatchWriter
}

var auditColumns = []string{
	"created_at", "user_id", "actor_email", "action", "resource_type", "resource_id",
	"method", "path", "status_code", "ip", "user_agent", "details",
}

func NewStore(pool *pgxpool.Pool) *Store {
	s := &Store{pool: pool}
	if pool != nil {
		s.writer = platformdb.NewBatchWriter(pool, platformdb.BatchConfig{
			Table:   pgx.Identifier{"api_audit_logs"},
			Columns: auditColumns,
			OnError: func(err error, rows int) {
				slog.Warn("api audit batch lost", "table", "api_audit_logs", "rows", rows, "err", err)
			},
		})
	}
	return s
}

// Close flushes queued audit rows. Call it after the HTTP server has drained
// and before the pool closes.
func (s *Store) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return s.writer.Close(ctx)
}

type Entry struct {
	UserID       *int64
	ActorEmail   string
	Action       string
	ResourceType string
	ResourceID   string
	Method       string
	Path         string
	StatusCode   int
	IP           string
	UserAgent    string
	Details      map[string]any
}

// Insert queues one audit row. It never blocks; it fails only when Details
// cannot be marshalled. The ctx is unused: the row outlives the request.
func (s *Store) Insert(_ context.Context, e Entry) error {
	if s == nil {
		return nil
	}
	details := []byte("{}")
	if e.Details != nil {
		b, err := json.Marshal(e.Details)
		if err != nil {
			return err
		}
		details = b
	}
	// details stays []byte: COPY encodes a Go string into jsonb as a JSON
	// string literal, not as the object.
	s.writer.Add(time.Now().UTC(), e.UserID, e.ActorEmail, e.Action, e.ResourceType, e.ResourceID,
		e.Method, e.Path, int32(e.StatusCode), e.IP, e.UserAgent, details)
	return nil
}

type APIAuditRow struct {
	ID           int64          `json:"id"`
	CreatedAt    string         `json:"createdAt"`
	UserID       *int64         `json:"userId,omitempty"`
	ActorEmail   string         `json:"actorEmail"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resourceType"`
	ResourceID   string         `json:"resourceId"`
	Method       string         `json:"method"`
	Path         string         `json:"path"`
	StatusCode   int            `json:"statusCode"`
	IP           string         `json:"ip"`
	UserAgent    string         `json:"userAgent"`
	Details      map[string]any `json:"details,omitempty"`
}

func (s *Store) List(ctx context.Context, limit int) ([]APIAuditRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id,
		       to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
		       user_id, actor_email, action, resource_type, resource_id,
		       method, path, status_code, ip, user_agent,
		       coalesce(details::text, '{}')
		FROM api_audit_logs ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIAuditRow
	for rows.Next() {
		var r APIAuditRow
		var det string
		if err := rows.Scan(&r.ID, &r.CreatedAt, &r.UserID, &r.ActorEmail, &r.Action, &r.ResourceType, &r.ResourceID,
			&r.Method, &r.Path, &r.StatusCode, &r.IP, &r.UserAgent, &det); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(det), &r.Details)
		out = append(out, r)
	}
	return out, rows.Err()
}
