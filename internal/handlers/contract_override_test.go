package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
)

// A reason to pass a contract limit is accepted only from someone holding the
// override permission; with no reason, nothing changes for anyone.
func TestOverrideContextNeedsThePermission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(perms []string, reason string) (int, bool) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Set(middleware.CtxPerms, perms)
		_, ok := overrideContext(c, reason)
		return w.Code, ok
	}
	if code, ok := run(nil, ""); !ok || code != http.StatusOK {
		t.Fatalf("no reason: ok=%v code=%d", ok, code)
	}
	if code, ok := run(nil, "  "); !ok || code != http.StatusOK {
		t.Fatalf("blank reason: ok=%v code=%d", ok, code)
	}
	if code, ok := run([]string{rbac.ChangePurchaseOrder}, "urgent"); ok || code != http.StatusForbidden {
		t.Fatalf("reason without the permission: ok=%v code=%d", ok, code)
	}
	if code, ok := run([]string{rbac.OverrideContractLimit}, "urgent"); !ok || code != http.StatusOK {
		t.Fatalf("reason with the permission: ok=%v code=%d", ok, code)
	}
}
