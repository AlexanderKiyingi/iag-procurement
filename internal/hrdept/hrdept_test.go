package hrdept

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func hrServer(t *testing.T, status *atomic.Int32, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/departments" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer svc" {
			t.Errorf("Authorization = %q", got)
		}
		if s := status.Load(); s != 200 {
			w.WriteHeader(int(s))
			return
		}
		_, _ = w.Write([]byte(`{"items":[
			{"code":"PRC","name":"Procurement","active":true},
			{"code":"FIN","name":"Finance","active":true},
			{"code":"OLD","name":"Old dept","active":false},
			{"code":"X","name":"  ","active":true}]}`))
	}))
}

func TestListResolveCacheAndStale(t *testing.T) {
	var status, calls atomic.Int32
	status.Store(200)
	srv := hrServer(t, &status, &calls)
	defer srv.Close()

	s := New(srv.URL+"/", func(context.Context) (string, error) { return "svc", nil }, nil)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	items, stale, err := s.List(ctx)
	if err != nil || stale {
		t.Fatalf("List: err=%v stale=%v", err, stale)
	}
	if len(items) != 2 || items[0].Name != "Finance" || items[1].Name != "Procurement" {
		t.Fatalf("items = %+v, want active named departments sorted", items)
	}
	// Cached within the TTL.
	_, _, _ = s.List(ctx)
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (cached)", calls.Load())
	}

	for _, c := range []struct{ in, want string }{{"procurement", "Procurement"}, {" PRC ", "Procurement"}, {"FIN", "Finance"}} {
		if name, known, checked := s.Resolve(ctx, c.in); !known || !checked || name != c.want {
			t.Errorf("Resolve(%q) = %q known=%v checked=%v", c.in, name, known, checked)
		}
	}
	if _, known, checked := s.Resolve(ctx, "Old dept"); known || !checked {
		t.Errorf("an inactive department must not resolve")
	}

	// HR down after the TTL: the last list is served, marked stale.
	status.Store(503)
	now = now.Add(DefaultTTL + time.Second)
	items, stale, err = s.List(ctx)
	if err != nil || !stale || len(items) != 2 {
		t.Fatalf("outage: items=%d stale=%v err=%v", len(items), stale, err)
	}
}

func TestNoListAtAll(t *testing.T) {
	var status, calls atomic.Int32
	status.Store(500)
	srv := hrServer(t, &status, &calls)
	defer srv.Close()
	s := New(srv.URL, func(context.Context) (string, error) { return "svc", nil }, nil)
	if _, _, err := s.List(context.Background()); err == nil {
		t.Fatal("want an error when HR never answered")
	}
	if name, known, checked := s.Resolve(context.Background(), "Procurement"); known || checked || name != "Procurement" {
		t.Fatalf("Resolve with no list = %q known=%v checked=%v", name, known, checked)
	}
	var nilSrc *Source
	if nilSrc.Configured() || New(" ", nil, nil) != nil {
		t.Fatal("empty base must give an unconfigured source")
	}
}
