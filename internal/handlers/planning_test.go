package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alvor-technologies/iag-authclient"
	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/ctxkeys"
	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
)

func gatewayCtx(claims *authclient.Claims) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(ctxkeys.AuthMode, "gateway")
	c.Set(ctxkeys.Claims, claims)
	c.Set(middleware.CtxSuper, claims.IsSuperuser)
	return c
}

func TestPlanScopeByRole(t *testing.T) {
	cases := []struct {
		name               string
		claims             authclient.Claims
		readQC, editQC     bool
		readPROD, editPROD bool
	}{
		{"procurement officer edits all", authclient.Claims{Groups: []string{"procurement-officer"}}, true, true, true, true},
		{"change_budget edits all", authclient.Claims{Permissions: []string{rbac.ChangeBudget}}, true, true, true, true},
		{"superuser edits all", authclient.Claims{IsSuperuser: true}, true, true, true, true},
		{"finance reads all, edits none", authclient.Claims{Groups: []string{"finance-accountant"}}, true, false, true, false},
		{"finance approver reads all", authclient.Claims{Permissions: []string{"finance.approve_budgets"}}, true, false, true, false},
		{"QC head: own department only", authclient.Claims{Groups: []string{"qc-lab-manager"}}, true, true, false, false},
		{"production head: own department only", authclient.Claims{Groups: []string{"Production-Manager"}}, false, false, true, true},
		{"plan grant alone scopes nothing", authclient.Claims{Permissions: []string{rbac.ViewPlans, rbac.ChangePlans}}, false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := tc.claims
			s := planScopeOf(gatewayCtx(&cl))
			// Department names reach the scope in any alias the budgets use.
			if got := s.canRead("Quality Control"); got != tc.readQC {
				t.Errorf("canRead(QC) = %v, want %v", got, tc.readQC)
			}
			if got := s.canEdit("QC"); got != tc.editQC {
				t.Errorf("canEdit(QC) = %v, want %v", got, tc.editQC)
			}
			if got := s.canRead("PROD"); got != tc.readPROD {
				t.Errorf("canRead(PROD) = %v, want %v", got, tc.readPROD)
			}
			if got := s.canEdit("production"); got != tc.editPROD {
				t.Errorf("canEdit(PROD) = %v, want %v", got, tc.editPROD)
			}
		})
	}
}

// The read and write gates accept either code of their pair.
func TestRequireAnyPermission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		perms []string
		want  int
	}{
		{[]string{rbac.ViewPlans}, http.StatusOK},
		{[]string{rbac.ViewSeed}, http.StatusOK},
		{[]string{rbac.ViewInbox}, http.StatusForbidden},
		{nil, http.StatusForbidden},
	} {
		r := gin.New()
		cl := &authclient.Claims{Permissions: tc.perms}
		r.Use(func(c *gin.Context) {
			c.Set(ctxkeys.AuthMode, "gateway")
			c.Set(ctxkeys.Claims, cl)
		})
		r.GET("/x", middleware.RequireAnyPermission(rbac.ViewPlans, rbac.ViewSeed), func(c *gin.Context) { c.Status(http.StatusOK) })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
		if w.Code != tc.want {
			t.Errorf("perms %v: code %d, want %d", tc.perms, w.Code, tc.want)
		}
	}
}
