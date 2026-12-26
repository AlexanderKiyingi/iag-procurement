package uom

// The live catalogue. Finance owns the unit list (finance.units and
// finance.unit_aliases, edited on its Units page). Every other service starts
// from the built-in list in defaults.go and then follows finance:
//
//   - at start-up and on a timer it loads GET /v1/units?include_retired=true
//     (FetchFinanceUnits + RunRefresher) and calls Apply;
//   - between loads it applies finance.unit.created / .updated / .retired
//     events as they arrive (UnitFromEvent + ApplyUnit).
//
// Default() returns whatever was applied last, so every existing call site
// picks up finance's units without changing. Finance's rows win over the
// built-in rows by code; built-in units finance does not list stay, so a
// service that cannot reach finance keeps working exactly as before.
// Retired units stay in the catalogue (old records keep converting); stopping
// new use of a retired unit is finance's rule, enforced where items list units.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	live      atomic.Pointer[Catalogue]
	liveMu    sync.Mutex // serialises Apply/ApplyUnit (readers never lock)
	appliedAt atomic.Int64
)

// Builtin returns the compiled-in starter catalogue, ignoring anything applied.
func Builtin() *Catalogue { return defaultCatalogue }

// Default returns the live catalogue: the built-in list with finance's units
// applied on top, or just the built-in list until something is applied.
func Default() *Catalogue {
	if c := live.Load(); c != nil {
		return c
	}
	return defaultCatalogue
}

// LastApplied is when finance's list was last applied (zero if never).
func LastApplied() time.Time {
	n := appliedAt.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// Apply replaces the live catalogue with the built-in list overlaid by units
// and aliases (finance's full list). Invalid rows are skipped. It returns the
// new catalogue.
func Apply(units []Unit, aliases map[string]string) *Catalogue {
	liveMu.Lock()
	defer liveMu.Unlock()
	c := overlay(defaultCatalogue, units, aliases)
	live.Store(c)
	appliedAt.Store(time.Now().UnixNano())
	return c
}

// ApplyUnit adds or replaces one unit in the live catalogue (a finance.unit.*
// event). Aliases are kept.
func ApplyUnit(u Unit) {
	liveMu.Lock()
	defer liveMu.Unlock()
	live.Store(overlay(Default(), []Unit{u}, nil))
}

// overlay copies base and lays units/aliases over it.
func overlay(base *Catalogue, units []Unit, aliases map[string]string) *Catalogue {
	all := base.Units()
	idx := make(map[string]int, len(all))
	for i, u := range all {
		idx[strings.ToLower(u.Code)] = i
	}
	for _, u := range units {
		u.Code = strings.TrimSpace(u.Code)
		if !validUnit(u) {
			continue
		}
		if i, ok := idx[strings.ToLower(u.Code)]; ok {
			all[i] = u
			continue
		}
		idx[strings.ToLower(u.Code)] = len(all)
		all = append(all, u)
	}
	merged := base.Aliases()
	for a, code := range aliases {
		merged[strings.ToLower(strings.TrimSpace(a))] = strings.TrimSpace(code)
	}
	// An alias must not shadow a unit code (that would make Lookup ambiguous).
	for a := range merged {
		if _, isCode := idx[a]; isCode {
			delete(merged, a)
		}
	}
	return NewCatalogue(all, merged)
}

func validUnit(u Unit) bool {
	if u.Code == "" || !ValidFamily(u.Family) {
		return false
	}
	if math.IsNaN(u.ToRef) || math.IsInf(u.ToRef, 0) || u.ToRef < 0 {
		return false
	}
	return u.Decimals >= 0 && u.Decimals <= 9
}

// UnitFromEvent reads the payload of a finance.unit.created / .updated /
// .retired event (stockitems.UnitEvent in finance).
func UnitFromEvent(payload map[string]any) (Unit, error) {
	str := func(k string) string { s, _ := payload[k].(string); return strings.TrimSpace(s) }
	num := func(k string) float64 {
		switch v := payload[k].(type) {
		case float64:
			return v
		case json.Number:
			f, _ := v.Float64()
			return f
		case int:
			return float64(v)
		case int64:
			return float64(v)
		}
		return 0
	}
	u := Unit{
		Code: str("code"), Name: str("name"), Symbol: str("symbol"), Family: Family(str("family")),
		ToRef: num("to_ref"), Decimals: int(num("decimals")), ISOCode: str("iso_code"), UCUMCode: str("ucum_code"),
		Active: true,
	}
	if a, ok := payload["active"].(bool); ok {
		u.Active = a
	}
	if !validUnit(u) {
		return Unit{}, fmt.Errorf("uom: unit event has no valid code/family/factor: %v", payload)
	}
	return u, nil
}

// TokenFunc returns a bearer token for calling finance (a service token).
type TokenFunc func(ctx context.Context) (string, error)

// FetchFinanceUnits loads finance's full unit list (retired ones included) and
// aliases from baseURL (finance's root, e.g. http://iag-finance.railway.internal:3006).
func FetchFinanceUnits(ctx context.Context, hc *http.Client, baseURL string, token TokenFunc) ([]Unit, map[string]string, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, nil, errors.New("uom: finance URL not configured")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/units?include_retired=true", nil)
	if err != nil {
		return nil, nil, err
	}
	if token != nil {
		t, err := token(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("uom: finance token: %w", err)
		}
		if t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("uom: finance /v1/units answered %d", res.StatusCode)
	}
	var out struct {
		Units   []Unit            `json:"units"`
		Aliases map[string]string `json:"aliases"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, fmt.Errorf("uom: finance /v1/units: %w", err)
	}
	if len(out.Units) == 0 {
		return nil, nil, errors.New("uom: finance /v1/units returned no units")
	}
	return out.Units, out.Aliases, nil
}

// RunRefresher loads finance's units now and then every `every` (default 15
// minutes) until ctx ends. Failures are logged and the last good catalogue is
// kept (the built-in list until the first success).
func RunRefresher(ctx context.Context, every time.Duration, fetch func(context.Context) ([]Unit, map[string]string, error), log *slog.Logger) {
	if every <= 0 {
		every = 15 * time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	load := func() {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		units, aliases, err := fetch(cctx)
		if err != nil {
			log.Warn("units: could not load finance's unit list; keeping the current one", "err", err)
			return
		}
		c := Apply(units, aliases)
		log.Info("units: finance's unit list applied", "units", len(units), "catalogue", len(c.units))
	}
	load()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			load()
		}
	}
}

// Unit event types, as finance publishes them on its topic.
const (
	EventUnitCreated = "finance.unit.created"
	EventUnitUpdated = "finance.unit.updated"
	EventUnitRetired = "finance.unit.retired"
)

// IsUnitEvent reports whether eventType is a finance.unit.* event.
func IsUnitEvent(eventType string) bool {
	return eventType == EventUnitCreated || eventType == EventUnitUpdated || eventType == EventUnitRetired
}
