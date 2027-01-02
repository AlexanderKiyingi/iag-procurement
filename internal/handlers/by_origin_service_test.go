package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alvor-technologies/iag-authclient"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"iag-procurement/backend/internal/config"
	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
)

// The whole router as production mounts it (AUTH_MODE=jwt): fleet's token
// reaches the lookup by origin and nothing else, the CRM's also suppliers and
// purchase orders. There is no database here, so
// reaching the handler answers 503.
func TestServiceTokensReachOnlyTheirReads(t *testing.T) {
	gin.SetMode(gin.TestMode)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k", "n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	defer jwks.Close()
	v := authclient.NewVerifier(jwks.URL, "iss", "iag.procurement")
	if err := v.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	sign := func(client string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": "iss", "aud": "iag.procurement", "exp": time.Now().Add(time.Hour).Unix(),
			"sub": "client:" + client, "principal_type": "service", "client_id": client,
			"permissions": []string{"platform.add_servicecall"},
		})
		tok.Header["kid"] = "k"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	bearer, crm := sign("iag-fleet"), sign("iag-crm")
	person := func(permission string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": "iss", "aud": "iag.procurement", "exp": time.Now().Add(time.Hour).Unix(),
			"sub": "11111111-1111-4111-8111-111111111111", "principal_type": "user", "permissions": []string{permission},
		})
		tok.Header["kid"] = "k"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	stranger, receiver := person(rbac.ViewOwnPO), person(rbac.AddGrn)

	r := gin.New()
	// The lists read a database this test has none of: past the door, they fail.
	r.Use(gin.RecoveryWithWriter(io.Discard))
	NewAPI(Deps{Config: &config.Config{AuthMode: "jwt"}, RBAC: &rbac.Store{},
		PlatformAuth: middleware.NewPlatformAuth(middleware.PlatformAuthOptions{Mode: "jwt", Verifier: v})}).Mount(r)

	do := func(method, path, token string) int {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	const byOrigin = "/api/v1/requisitions/by-origin"
	if got := do("GET", byOrigin+"?system=fleet&ref=x", bearer); got != http.StatusServiceUnavailable {
		t.Errorf("service by origin: %d, want 503 from the handler", got)
	}
	if got := do("GET", byOrigin, ""); got != http.StatusUnauthorized {
		t.Errorf("nobody by origin: %d, want 401", got)
	}
	// Fleet asks about a department's limit; a person needs the right to set them.
	const limitCheck = "/api/v1/approval-limits/check"
	if got := do("POST", limitCheck, bearer); got != http.StatusServiceUnavailable {
		t.Errorf("service limit check: %d, want 503 from the handler", got)
	}
	if got := do("POST", limitCheck, stranger); got != http.StatusForbidden {
		t.Errorf("no permission limit check: %d, want 403", got)
	}
	// The CRM's three reads, and only for the CRM.
	crmReads := map[string]bool{"/api/v1/vendors": true, "/api/v1/purchase-orders": true, "/api/v1/purchase-orders/:id": true}
	// Someone signed in without the permission is refused before anything is read.
	for _, path := range []string{byOrigin + "?system=fleet&ref=x", "/api/v1/vendors", "/api/v1/purchase-orders", "/api/v1/purchase-orders/x"} {
		if got := do("GET", path, stranger); got != http.StatusForbidden {
			t.Errorf("no permission %s: %d, want 403", path, got)
		}
	}
	// Whoever records receipts reads the order and its items, not the rest.
	for path, refused := range map[string]bool{"/api/v1/purchase-orders": false, "/api/v1/purchase-orders/x": false, "/api/v1/items": false,
		"/api/v1/vendors": true, "/api/v1/budgets": true, "/api/v1/invoices": true, "/api/v1/buying-process": true} {
		if got := do("GET", path, receiver); (got == http.StatusForbidden) != refused {
			t.Errorf("receiver %s: %d, refused should be %v", path, got, refused)
		}
	}
	seen := 0
	for _, rt := range r.Routes() {
		if rt.Path == byOrigin || rt.Path == limitCheck || len(rt.Path) < 8 || rt.Path[:8] != "/api/v1/" {
			continue
		}
		if rt.Method == "GET" && crmReads[rt.Path] {
			seen++
			if got := do(rt.Method, rt.Path, crm); got < 500 {
				t.Errorf("crm %s: %d, want the handler", rt.Path, got)
			}
		} else if got := do(rt.Method, rt.Path, crm); got != http.StatusUnauthorized {
			t.Errorf("crm %s %s: %d, want 401", rt.Method, rt.Path, got)
		}
		if got := do(rt.Method, rt.Path, bearer); got != http.StatusUnauthorized {
			t.Errorf("service %s %s: %d, want 401", rt.Method, rt.Path, got)
		}
	}
	if seen != len(crmReads) {
		t.Errorf("%d of the CRM's reads are mounted, want %d", seen, len(crmReads))
	}
}
