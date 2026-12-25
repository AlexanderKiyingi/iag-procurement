// Package hrdept reads HR's department list (iag-erp GET /api/v1/departments).
//
// HR owns departments. Procurement charges budgets and requests to a
// department by name, so the names it stores must be HR's. This package keeps
// a short-lived copy of HR's active departments for the department picker and
// for checking a name on save.
//
// The list is read with procurement's own service token (client credentials,
// audience iag.erp), because buyers do not hold erp.view_employee. It is cached
// for TTL; when HR cannot be reached the last list read is served and marked
// stale, so a short HR outage does not stop purchasing.
package hrdept

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Department is one of HR's departments, as the picker shows it.
type Department struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// TokenFunc returns a bearer token for HR. nil sends no Authorization header.
type TokenFunc func(ctx context.Context) (string, error)

// DefaultTTL is how long a list read from HR is used before reading it again.
const DefaultTTL = 5 * time.Minute

// Source is a cached reader of HR's departments. A nil *Source is valid and
// reports Configured() == false.
type Source struct {
	base  string
	token TokenFunc
	http  *http.Client
	ttl   time.Duration
	now   func() time.Time

	mu      sync.Mutex
	list    []Department
	fetched time.Time
}

// New returns a Source for HR at base (UPSTREAM_ERP), or nil when base is
// empty: procurement then has no department list and keeps today's behaviour.
func New(base string, token TokenFunc, client *http.Client) *Source {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Source{base: base, token: token, http: client, ttl: DefaultTTL, now: time.Now}
}

// Configured reports whether an HR address is set.
func (s *Source) Configured() bool { return s != nil }

// List returns HR's active departments sorted by name. stale is true when HR
// could not be reached and an earlier list is served. err is non-nil only when
// there is no list at all.
func (s *Source) List(ctx context.Context) (items []Department, stale bool, err error) {
	if s == nil {
		return nil, false, fmt.Errorf("hr departments: not configured")
	}
	s.mu.Lock()
	if s.list != nil && s.now().Sub(s.fetched) < s.ttl {
		out := append([]Department(nil), s.list...)
		s.mu.Unlock()
		return out, false, nil
	}
	s.mu.Unlock()

	fresh, ferr := s.fetch(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()
	if ferr != nil {
		if s.list != nil {
			return append([]Department(nil), s.list...), true, nil
		}
		return nil, false, ferr
	}
	s.list = fresh
	s.fetched = s.now()
	return append([]Department(nil), fresh...), false, nil
}

// Resolve matches raw against HR's departments by name or code, ignoring case
// and surrounding space, and returns HR's spelling of the name. known is false
// when raw matches nothing. checked is false when no list could be read, so
// the caller can decide what an unchecked name means.
func (s *Source) Resolve(ctx context.Context, raw string) (name string, known, checked bool) {
	raw = strings.TrimSpace(raw)
	items, _, err := s.List(ctx)
	if err != nil {
		return raw, false, false
	}
	for _, d := range items {
		if strings.EqualFold(d.Name, raw) || (d.Code != "" && strings.EqualFold(d.Code, raw)) {
			return d.Name, true, true
		}
	}
	return raw, false, true
}

type erpDepartment struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	Active bool   `json:"active"`
}

func (s *Source) fetch(ctx context.Context) ([]Department, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/api/v1/departments", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if s.token != nil {
		tok, err := s.token(ctx)
		if err != nil {
			return nil, fmt.Errorf("hr departments: token: %w", err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	res, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hr departments: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("hr departments: read: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hr departments: HTTP %d", res.StatusCode)
	}
	var payload struct {
		Items []erpDepartment `json:"items"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("hr departments: decode: %w", err)
	}
	out := make([]Department, 0, len(payload.Items))
	for _, d := range payload.Items {
		name := strings.TrimSpace(d.Name)
		if !d.Active || name == "" {
			continue
		}
		out = append(out, Department{Code: strings.TrimSpace(d.Code), Name: name})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}
