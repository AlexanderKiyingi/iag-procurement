package repo

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The procurement app's own settings (request-email contacts, enabled tabs,
// company details, document terms, ...). They lived on the legacy Go API,
// which this deployment retired. Names are kept as the app sends them, so a
// setting the service has never heard of is kept too.

// MaxAppSettingBytes bounds one setting; a company logo is the largest expected.
const MaxAppSettingBytes = 2 << 20

// maxAppSettingNameLen bounds a name.
const maxAppSettingNameLen = 96

var appSettingNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]*$`)

// ValidAppSettingName reports whether name is a well-formed setting name.
func ValidAppSettingName(name string) bool {
	return len(name) <= maxAppSettingNameLen && appSettingNameRE.MatchString(name)
}

// ErrRevisionConflict is a write against a revision that is no longer current.
var ErrRevisionConflict = errors.New("setting changed since it was read")

// AppSetting is one stored setting.
type AppSetting struct {
	Name      string          `json:"name"`
	Value     json.RawMessage `json:"value"`
	Revision  int64           `json:"revision"`
	UpdatedBy string          `json:"updatedBy,omitempty"`
}

// RevisionText is the revision as the app carries it; "" before the first save.
func (s AppSetting) RevisionText() string {
	if s.Revision == 0 {
		return ""
	}
	return strconv.FormatInt(s.Revision, 10)
}

// ListAppSettings returns every stored setting's value by name.
func (p *Procurement) ListAppSettings(ctx context.Context) (map[string]json.RawMessage, error) {
	rows, err := p.pool.Query(ctx, `SELECT name, value FROM app_settings ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var name string
		var value []byte
		if err := rows.Scan(&name, &value); err != nil {
			return nil, err
		}
		out[name] = json.RawMessage(value)
	}
	return out, rows.Err()
}

// GetAppSetting returns one setting; one never saved has no value, revision 0.
func (p *Procurement) GetAppSetting(ctx context.Context, name string) (AppSetting, error) {
	out := AppSetting{Name: name}
	if !ValidAppSettingName(name) {
		return out, ErrInvalidArgument
	}
	var value []byte
	err := p.pool.QueryRow(ctx, `SELECT value, revision, updated_by FROM app_settings WHERE name = $1`, name).
		Scan(&value, &out.Revision, &out.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Value = json.RawMessage(value)
	return out, nil
}

// PutAppSetting saves a setting. With expected set, the write lands only on
// that revision; otherwise ErrRevisionConflict comes back with the current
// setting so the caller can show it. by is who changed it.
func (p *Procurement) PutAppSetting(ctx context.Context, name string, value json.RawMessage, expected, by string) (AppSetting, error) {
	cur := AppSetting{Name: name}
	if !ValidAppSettingName(name) || len(value) == 0 || len(value) > MaxAppSettingBytes || !json.Valid(value) {
		return cur, ErrInvalidArgument
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return cur, err
	}
	defer tx.Rollback(ctx)

	// Lock the name first (a row that does not exist yet cannot be locked).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('app_settings:' || $1))`, name); err != nil {
		return cur, err
	}
	var currentValue []byte
	err = tx.QueryRow(ctx, `SELECT value, revision, updated_by FROM app_settings WHERE name = $1`, name).
		Scan(&currentValue, &cur.Revision, &cur.UpdatedBy)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return cur, err
	}
	cur.Value = json.RawMessage(currentValue)
	if want := strings.TrimSpace(expected); want != "" {
		if n, perr := strconv.ParseInt(want, 10, 64); perr != nil || n != cur.Revision {
			return cur, ErrRevisionConflict
		}
	}
	saved := AppSetting{Name: name}
	var stored []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO app_settings (name, value, revision, updated_by, updated_at)
		VALUES ($1, $2::jsonb, 1, $3, NOW())
		ON CONFLICT (name) DO UPDATE SET
		  value = EXCLUDED.value,
		  revision = app_settings.revision + 1,
		  updated_by = EXCLUDED.updated_by,
		  updated_at = NOW()
		RETURNING value, revision, updated_by`, name, []byte(value), strings.TrimSpace(by)).
		Scan(&stored, &saved.Revision, &saved.UpdatedBy)
	if err != nil {
		return cur, err
	}
	saved.Value = json.RawMessage(stored)
	if err := tx.Commit(ctx); err != nil {
		return cur, err
	}
	if name == LowStockSharedDeptSetting {
		p.lsMu.Lock()
		p.lsAt = time.Time{}
		p.lsMu.Unlock()
	}
	return saved, nil
}
