package handlers

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequestOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/requests", nil)
	c.Request.Header.Set("X-IAG-App", "iag-hr")
	if got := requestOrigin(c, ""); got != "hr" {
		t.Fatalf("header: %q", got)
	}
	if got := requestOrigin(c, "Production"); got != "production" {
		t.Fatalf("body: %q", got)
	}
	// A person may not pose as a service's own origin.
	c.Request.Header.Set("X-IAG-App", "warehouse")
	if got := requestOrigin(c, "fleet"); got != "staff" {
		t.Fatalf("reserved: %q", got)
	}
	if got := requestOrigin(c, "bad name!"); got != "staff" {
		t.Fatalf("invalid: %q", got)
	}
	for in, want := range map[string]string{"": "Medium", "urgent": "High", "LOW": "Low"} {
		if got, ok := normalizeRequestPriority(in); !ok || got != want {
			t.Errorf("%q -> %q %v", in, got, ok)
		}
	}
	if _, ok := normalizeRequestPriority("whenever"); ok {
		t.Error("accepted an unknown priority")
	}
}
