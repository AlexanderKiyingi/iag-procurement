package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/config"
	"iag-procurement/backend/internal/hrdept"
)

func fakeHR(t *testing.T) *hrdept.Source {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"code":"PRC","name":"Procurement","active":true},{"code":"FIN","name":"Finance","active":true}]}`))
	}))
	t.Cleanup(srv.Close)
	return hrdept.New(srv.URL, func(context.Context) (string, error) { return "svc", nil }, nil)
}

func getJSON(t *testing.T, a *API, path string, h gin.HandlerFunc) map[string]any {
	t.Helper()
	r := gin.New()
	r.GET(path, h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCapabilities(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hr := fakeHR(t)
	cases := []struct {
		name          string
		a             *API
		invoices, dep bool
		budgets       bool
	}{
		{"all off", &API{cfg: &config.Config{}}, false, false, false},
		{"budgets in finance", &API{cfg: &config.Config{BudgetsFromFinance: true}}, false, false, true},
		{"invoices in finance", &API{cfg: &config.Config{InvoicesInFinance: true}}, true, false, false},
		// The department switch only counts when HR is configured.
		{"dept switch without HR", &API{cfg: &config.Config{DepartmentsFromHR: true}}, false, false, false},
		{"dept switch with HR", &API{cfg: &config.Config{DepartmentsFromHR: true}, departments: hr}, false, true, false},
		{"no config", &API{}, false, false, false},
	}
	for _, c := range cases {
		out := getJSON(t, c.a, "/capabilities", c.a.getCapabilities)
		if out["invoicesInFinance"] != c.invoices || out["departmentsFromHR"] != c.dep || out["budgetsFromFinance"] != c.budgets {
			t.Errorf("%s: %v", c.name, out)
		}
	}
}

func TestListDepartments(t *testing.T) {
	gin.SetMode(gin.TestMode)
	none := &API{cfg: &config.Config{}}
	if out := getJSON(t, none, "/departments", none.listDepartments); out["configured"] != false || len(out["items"].([]any)) != 0 {
		t.Fatalf("unconfigured: %v", out)
	}
	a := &API{cfg: &config.Config{}, departments: fakeHR(t)}
	out := getJSON(t, a, "/departments", a.listDepartments)
	items := out["items"].([]any)
	if out["configured"] != true || out["stale"] != false || len(items) != 2 || items[0].(map[string]any)["name"] != "Finance" {
		t.Fatalf("configured: %v", out)
	}
}

func checkDept(a *API, raw string) (int, string, string) {
	r := gin.New()
	var got string
	r.POST("/x", func(c *gin.Context) {
		name, ok := a.checkDepartment(c, raw)
		if ok {
			got = name
			c.Status(http.StatusNoContent)
		}
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
	return w.Code, w.Body.String(), got
}

func TestCheckDepartment(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hr := fakeHR(t)
	on := &API{cfg: &config.Config{DepartmentsFromHR: true}, departments: hr}
	off := &API{cfg: &config.Config{}, departments: hr}

	// HR's spelling is stored, by name or code, either way.
	for _, a := range []*API{on, off} {
		if code, _, got := checkDept(a, " procurement "); code != http.StatusNoContent || got != "Procurement" {
			t.Fatalf("known name: %d %q", code, got)
		}
		if code, _, got := checkDept(a, "fin"); code != http.StatusNoContent || got != "Finance" {
			t.Fatalf("code: %d %q", code, got)
		}
	}
	// Unknown: refused with the switch on, kept as typed with it off.
	if code, body, _ := checkDept(on, "Procurment"); code != http.StatusUnprocessableEntity || !strings.Contains(body, "HR's list") {
		t.Fatalf("unknown, switch on: %d %s", code, body)
	}
	if code, _, got := checkDept(off, "Procurment"); code != http.StatusNoContent || got != "Procurment" {
		t.Fatalf("unknown, switch off: %d %q", code, got)
	}
	// Blank stays blank; no HR configured changes nothing.
	if code, _, got := checkDept(on, "  "); code != http.StatusNoContent || got != "" {
		t.Fatalf("blank: %d %q", code, got)
	}
	noHR := &API{cfg: &config.Config{DepartmentsFromHR: true}}
	if code, _, got := checkDept(noHR, "Anything"); code != http.StatusNoContent || got != "Anything" {
		t.Fatalf("no HR: %d %q", code, got)
	}
}

// With the switch on, creating and deleting budgets is refused before the
// store is touched, in plain words.
func TestBudgetsFromFinanceRefusesCreateAndDelete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a := &API{cfg: &config.Config{BudgetsFromFinance: true}}
	r := gin.New()
	r.POST("/budgets", a.postBudget)
	r.DELETE("/budgets/:id", a.deleteBudget)
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/budgets", strings.NewReader(`{"code":"X","allocated":1}`)),
		httptest.NewRequest(http.MethodDelete, "/budgets/abc", nil),
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Budgets are made in Finance") {
			t.Errorf("%s %s: %d %s", req.Method, req.URL.Path, w.Code, w.Body.String())
		}
	}
}
