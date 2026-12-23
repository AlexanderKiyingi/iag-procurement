package handlers

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/config"
	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/iam"
	"iag-procurement/backend/internal/migrate"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// With APPROVAL_CHAINS_FROM_DB on, the shared admin routes replace the old
// desk-matrix ones. gin panics at startup on a clashing route, so mounting
// the whole router is the test. Requires TEST_DATABASE_URL.
func TestRouterMountsWithStoredApprovalChains(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL")
	}
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatal(err)
	}
	p := repo.NewProcurement(pool)
	if err := p.UseChainStore(ctx); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	store := rbac.NewStore(pool)
	NewAPI(Deps{Pool: pool, Procurement: p, Config: &config.Config{AuthMode: "legacy"}, RBAC: store,
		IAM: iam.NewService(store, []byte("test-secret-test-secret-test-secret"), time.Hour)}).Mount(r)

	want := map[string]bool{
		"GET /api/v1/admin/approval-chains":                 false,
		"PUT /api/v1/admin/approval-chains/:chain":          false,
		"POST /api/v1/admin/approval-chains/:chain/confirm": false,
		"DELETE /api/v1/admin/approval-chains/:chain/draft": false,
		"GET /api/v1/admin/approval-chains/:chain/history":  false,
		"POST /api/v1/admin/approval-chains/reload":         false,
		"GET /api/v1/requisitions/approval-chains":          false,
	}
	for _, rt := range r.Routes() {
		k := rt.Method + " " + rt.Path
		if _, ok := want[k]; ok {
			want[k] = true
		}
		if strings.Contains(k, "/admin/approval-chains") && strings.Contains(rt.Handler, "DeskMatrix") {
			t.Errorf("old desk-matrix route still mounted: %s (%s)", k, rt.Handler)
		}
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("route %s not mounted", k)
		}
	}
}
