package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/config"
)

func checkShared(a *API, raw string) (int, string) {
	r := gin.New()
	var out string
	r.POST("/x", func(c *gin.Context) {
		v, ok := a.checkSharedDeptSetting(c, json.RawMessage(raw))
		if ok {
			out = string(v)
			c.Status(http.StatusNoContent)
		}
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
	return w.Code, out
}

func TestCheckSharedDeptSetting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hr := &API{cfg: &config.Config{}, departments: fakeHR(t)}
	if code, out := checkShared(hr, `" fin "`); code != http.StatusNoContent || out != `"FIN"` {
		t.Fatalf("known code: %d %s", code, out)
	}
	if code, out := checkShared(hr, `""`); code != http.StatusNoContent || out != `""` {
		t.Fatalf("blank: %d %s", code, out)
	}
	if code, _ := checkShared(hr, `"NOPE"`); code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown code: %d", code)
	}
	// A department's name is not its code.
	if code, _ := checkShared(hr, `"Finance"`); code != http.StatusUnprocessableEntity {
		t.Fatalf("name: %d", code)
	}
	if code, _ := checkShared(hr, `42`); code != http.StatusBadRequest {
		t.Fatalf("non-string: %d", code)
	}
	if code, _ := checkShared(hr, `null`); code != http.StatusNoContent {
		// null decodes to "" and is stored as blank.
		t.Fatalf("null: %d", code)
	}
	// HR not configured: kept as typed.
	none := &API{cfg: &config.Config{}}
	if code, out := checkShared(none, `"STORES"`); code != http.StatusNoContent || !strings.Contains(out, "STORES") {
		t.Fatalf("no HR: %d %s", code, out)
	}
}
