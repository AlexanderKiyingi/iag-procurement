package uom

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// resetLive puts the package back on the built-in list after a test.
func resetLive(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { live.Store(nil); appliedAt.Store(0) })
}

func TestApplyOverlaysFinanceUnits(t *testing.T) {
	resetLive(t)
	if Default() != Builtin() {
		t.Fatal("before anything is applied Default must be the built-in list")
	}
	// Finance adds a pound and a crate, and renames kg; it does not list "mg".
	Apply([]Unit{
		{Code: "lb", Name: "Pound", Symbol: "lb", Family: Mass, ToRef: 0.45359237, Decimals: 3, Active: true},
		{Code: "crate", Name: "Crate", Symbol: "crate", Family: Packaging, Decimals: 0, Active: true},
		{Code: "kg", Name: "Kilo", Symbol: "kg", Family: Mass, ToRef: 1, Decimals: 3, Active: true},
	}, map[string]string{"pounds": "lb", "kg": "g"})

	c := Default()
	got, err := c.ConvertValue(10, "lb", "kg")
	if err != nil || Round(got, 4) != 4.5359 {
		t.Fatalf("10 lb = %v kg (%v), want 4.5359", got, err)
	}
	if code, ok := c.Canonical("Pounds"); !ok || code != "lb" {
		t.Fatalf("alias pounds → %q %v", code, ok)
	}
	if u, _ := c.Lookup("kg"); u.Name != "Kilo" {
		t.Fatalf("finance's row must win by code, got %q", u.Name)
	}
	if code, _ := c.Canonical("kg"); code != "kg" {
		t.Fatal("an alias must never shadow a unit code")
	}
	if _, ok := c.Lookup("mg"); !ok {
		t.Fatal("built-in units finance does not list must stay")
	}
	// A new mass unit resolves on an item whose base is kg without being listed on it.
	conv, err := c.Resolve(Item{Base: "kg"}, 2, "lb", Purchase)
	if err != nil || Round(conv.BaseQty, 4) != 0.9072 {
		t.Fatalf("2 lb on a kg item = %+v, %v", conv, err)
	}
	if LastApplied().IsZero() {
		t.Fatal("LastApplied must be set")
	}
}

func TestApplySkipsInvalidRows(t *testing.T) {
	resetLive(t)
	Apply([]Unit{{Code: "", Family: Mass}, {Code: "x", Family: "nonsense"}, {Code: "y", Family: Mass, ToRef: -1}}, nil)
	for _, code := range []string{"x", "y"} {
		if _, ok := Default().Lookup(code); ok {
			t.Fatalf("invalid unit %q was applied", code)
		}
	}
}

func TestApplyUnitFromEvent(t *testing.T) {
	resetLive(t)
	var payload map[string]any
	_ = json.Unmarshal([]byte(`{"code":"nmi","name":"Nautical mile","symbol":"nmi","family":"length","to_ref":1852,"decimals":2,"iso_code":"NMI","ucum_code":"[nmi_i]","active":true}`), &payload)
	u, err := UnitFromEvent(payload)
	if err != nil {
		t.Fatal(err)
	}
	ApplyUnit(u)
	if got, err := Default().ConvertValue(1, "nmi", "km"); err != nil || got != 1.852 {
		t.Fatalf("1 nmi = %v km (%v)", got, err)
	}
	// A retire keeps the unit (old records convert) but marks it inactive.
	payload["active"] = false
	u, _ = UnitFromEvent(payload)
	ApplyUnit(u)
	if got, ok := Default().Lookup("nmi"); !ok || got.Active {
		t.Fatalf("retired unit: %+v %v", got, ok)
	}
	if _, err := UnitFromEvent(map[string]any{"code": "z"}); err == nil {
		t.Fatal("an event without a family must be refused")
	}
}

func TestFetchFinanceUnitsAndRefresher(t *testing.T) {
	resetLive(t)
	var auth string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		if r.URL.Path != "/v1/units" || r.URL.Query().Get("include_retired") != "true" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"units":   []map[string]any{{"code": "lb", "name": "Pound", "symbol": "lb", "family": "mass", "to_ref": 0.45359237, "decimals": 3, "active": true, "created_by": "x"}},
			"aliases": map[string]string{"lbs": "lb"},
		})
	}))
	defer srv.Close()

	token := func(context.Context) (string, error) { return "tok", nil }
	units, aliases, err := FetchFinanceUnits(context.Background(), srv.Client(), srv.URL+"/", token)
	if err != nil || len(units) != 1 || aliases["lbs"] != "lb" {
		t.Fatalf("fetch: %v %v %v", units, aliases, err)
	}
	mu.Lock()
	if auth != "Bearer tok" {
		t.Fatalf("Authorization = %q", auth)
	}
	mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunRefresher(ctx, time.Hour, func(c context.Context) ([]Unit, map[string]string, error) {
			return FetchFinanceUnits(c, srv.Client(), srv.URL, token)
		}, nil)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := Default().Lookup("lbs"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refresher never applied finance's list")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestRefresherKeepsCatalogueOnFailure(t *testing.T) {
	resetLive(t)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	RunRefresher(ctx, time.Hour, func(context.Context) ([]Unit, map[string]string, error) {
		calls++
		return nil, nil, errors.New("finance down")
	}, nil)
	if calls != 1 || Default() != Builtin() {
		t.Fatalf("calls=%d; a failed load must leave the built-in list", calls)
	}
}

func TestEnergyFamily(t *testing.T) {
	got, err := Builtin().ConvertValue(36, "MJ", "kWh")
	if err != nil || Round(got, 6) != 10 {
		t.Fatalf("36 MJ = %v kWh (%v)", got, err)
	}
}
