package repo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestAppSettingNames(t *testing.T) {
	for _, ok := range []string{"manager-settings", "form-options:receipt", "a", "request-email-contacts", "x.y_z"} {
		if !ValidAppSettingName(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "-lead", "Upper", "has space", "a/b", "../x", "a?b", strings.Repeat("a", 97)} {
		if ValidAppSettingName(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}

// Requires TEST_DATABASE_URL; skipped otherwise.
func TestAppSettingsKeepRevisionsAndUnknownNames(t *testing.T) {
	_, p := budgetControlPool(t)
	ctx := context.Background()
	name := "t-" + strings.ToLower(uuid.NewString())

	// Never saved: no value, no revision.
	got, err := p.GetAppSetting(ctx, name)
	if err != nil || len(got.Value) != 0 || got.RevisionText() != "" {
		t.Fatalf("unset: %+v %v", got, err)
	}

	// A name the service has never heard of is kept.
	first, err := p.PutAppSetting(ctx, name, json.RawMessage(`[{"role":"Buyer","email":"a@b.c"}]`), "", "ann@iag")
	if err != nil || first.Revision != 1 || first.UpdatedBy != "ann@iag" {
		t.Fatalf("first save: %+v %v", first, err)
	}
	second, err := p.PutAppSetting(ctx, name, json.RawMessage(`[]`), "1", "bob@iag")
	if err != nil || second.Revision != 2 || second.UpdatedBy != "bob@iag" {
		t.Fatalf("second save: %+v %v", second, err)
	}

	// A stale revision is refused and answers the current setting.
	cur, err := p.PutAppSetting(ctx, name, json.RawMessage(`[1]`), "1", "ann@iag")
	if !errors.Is(err, ErrRevisionConflict) || cur.Revision != 2 || string(cur.Value) != "[]" {
		t.Fatalf("stale: %+v %v", cur, err)
	}
	// Not a number is stale too.
	if _, err := p.PutAppSetting(ctx, name, json.RawMessage(`[1]`), "abc", "ann@iag"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("garbled revision: %v", err)
	}
	// Without a revision the write lands.
	if s, err := p.PutAppSetting(ctx, name, json.RawMessage(`{"a":1}`), "", "ann@iag"); err != nil || s.Revision != 3 {
		t.Fatalf("blind save: %+v %v", s, err)
	}

	all, err := p.ListAppSettings(ctx)
	if err != nil || string(all[name]) != `{"a": 1}` && string(all[name]) != `{"a":1}` {
		t.Fatalf("list: %v %v", all[name], err)
	}

	// Bad names, bad JSON and oversize values are refused.
	if _, err := p.PutAppSetting(ctx, "Bad Name", json.RawMessage(`1`), "", "x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := p.PutAppSetting(ctx, name, json.RawMessage(`{nope`), "", "x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("bad json: %v", err)
	}
	big := json.RawMessage(`"` + strings.Repeat("x", MaxAppSettingBytes) + `"`)
	if _, err := p.PutAppSetting(ctx, name, big, "", "x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("oversize: %v", err)
	}
}
