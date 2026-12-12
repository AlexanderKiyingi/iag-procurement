package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// Only client.* actions with a target are accepted; nothing reaches the repo
// otherwise, so a client cannot write approval-looking audit rows.
func TestClientEventRejectsForeignActions(t *testing.T) {
	a := statusTestAPI()
	r := gin.New()
	r.POST("/audit/client-events", a.postClientEvent)
	for _, body := range []string{
		`not json`,
		`{"action":"requisition.approved","target":"REQ-1"}`,
		`{"action":"client.save_failed","target":"  "}`,
		`{"action":"","target":"x"}`,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/audit/client-events", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", body, w.Code)
		}
	}
}
