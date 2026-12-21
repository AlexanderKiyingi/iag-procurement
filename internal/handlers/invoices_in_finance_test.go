package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/config"
)

func postInvoiceStatus(a *API) (int, string) {
	r := gin.New()
	r.POST("/invoices", a.postInvoice)
	req := httptest.NewRequest(http.MethodPost, "/invoices", strings.NewReader(`{"vendorId":"v","amount":10}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// With PROCUREMENT_INVOICES_IN_FINANCE on, a new invoice is refused with 409
// and says where bills are entered; off, the handler goes on as before (here it
// stops at the unconfigured writer, 503, proving the switch is not consulted).
func TestPostInvoiceInvoicesInFinanceSwitch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	on := &API{cfg: &config.Config{InvoicesInFinance: true}}
	code, body := postInvoiceStatus(on)
	if code != http.StatusConflict || !strings.Contains(body, "entered in Finance") || !strings.Contains(body, "invoices_in_finance") {
		t.Fatalf("switch on: %d %s, want 409 pointing to Finance", code, body)
	}

	for name, a := range map[string]*API{"off": {cfg: &config.Config{}}, "no config": {}} {
		if code, body := postInvoiceStatus(a); code != http.StatusServiceUnavailable {
			t.Fatalf("switch %s: %d %s, want unchanged behaviour (503 from the unconfigured writer)", name, code, body)
		}
	}
}
