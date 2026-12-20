package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/config"
)

// A malformed year is refused before the repo is touched.
func TestReportsSummaryRejectsBadYear(t *testing.T) {
	a := statusTestAPI()
	r := gin.New()
	r.GET("/reports/summary", a.getReportsSummary)
	for _, y := range []string{"abc", "26", "20271", "-202", "1800"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/reports/summary?year="+y, nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("year=%q: code = %d, want 400", y, w.Code)
		}
	}
}

// nextActionDue must be a date; the handler answers 400 before the repo.
func TestPatchRequisitionRejectsBadNextActionDue(t *testing.T) {
	a := statusTestAPI()
	a.cfg = &config.Config{}
	r := gin.New()
	r.PATCH("/requisitions/:id", a.patchRequisition)
	code, out := doPatch(t, r, "/requisitions/r-1", `{"nextActionDue":"tomorrow"}`)
	if code != http.StatusBadRequest || out["error"] != "nextActionDue must be YYYY-MM-DD" {
		t.Fatalf("code = %d body = %v", code, out)
	}
}

// Bad dates are refused before the repo is touched.
func TestSpendReportRejectsBadDates(t *testing.T) {
	a := statusTestAPI()
	r := gin.New()
	r.GET("/reports/spend", a.getSpendReport)
	for _, q := range []string{"from=2026", "to=tomorrow", "from=2026-05-02&to=2026-05-01"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/reports/spend?"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: code = %d, want 400", q, w.Code)
		}
	}
}
