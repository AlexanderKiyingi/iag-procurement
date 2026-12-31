package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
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
// reaches the lookup by origin and nothing else. There is no database here, so
// reaching the handler answers 503.
func TestServiceTokenReachesOnlyByOrigin(t *testing.T) {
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
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": "iss", "aud": "iag.procurement", "exp": time.Now().Add(time.Hour).Unix(),
		"sub": "client:iag-fleet", "principal_type": "service", "client_id": "iag-fleet",
		"permissions": []string{"platform.add_servicecall"},
	})
	tok.Header["kid"] = "k"
	bearer, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}

	r := gin.New()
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
	for _, rt := range r.Routes() {
		if rt.Path == byOrigin || len(rt.Path) < 8 || rt.Path[:8] != "/api/v1/" {
			continue
		}
		if got := do(rt.Method, rt.Path, bearer); got != http.StatusUnauthorized {
			t.Errorf("service %s %s: %d, want 401", rt.Method, rt.Path, got)
		}
	}
}
