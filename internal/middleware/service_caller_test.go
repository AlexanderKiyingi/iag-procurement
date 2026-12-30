package middleware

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
	"github.com/google/uuid"
)

// Tokens shaped as iag-authentication makes them. A service's subject is
// "client:<name>", which used to be refused as an invalid user id, so no
// service could reach procurement at all.
func TestServiceCallerReachesOnlyRoutesOpenToServices(t *testing.T) {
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
	token := func(aud string, extra jwt.MapClaims) string {
		c := jwt.MapClaims{"iss": "iss", "aud": aud, "exp": time.Now().Add(time.Hour).Unix()}
		for k, val := range extra {
			c[k] = val
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
		tok.Header["kid"] = "k"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	svc := jwt.MapClaims{"sub": "client:iag-fleet", "principal_type": "service", "client_id": "iag-fleet", "permissions": []string{"platform.add_servicecall"}}
	person := func(perms ...string) jwt.MapClaims {
		return jwt.MapClaims{"sub": uuid.NewString(), "principal_type": "user", "permissions": perms}
	}

	m := NewPlatformAuth(PlatformAuthOptions{Mode: "jwt", Verifier: v})
	r := gin.New()
	r.Use(m.AttachPrincipal())
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	r.GET("/open", m.RequireServiceOrPermission("procurement.view_seed"), ok)
	r.GET("/people", m.RequireAuth(), ok)

	for _, tc := range []struct {
		name, path, token string
		want              int
	}{
		{"service on its route", "/open", token("iag.procurement", svc), 200},
		{"service elsewhere", "/people", token("iag.procurement", svc), 401},
		{"service with a token for finance", "/open", token("iag.finance", svc), 401},
		{"subject that only looks like a service", "/open", token("iag.procurement", jwt.MapClaims{"sub": "client:iag-fleet"}), 401},
		{"person with the permission", "/open", token("iag.procurement", person("procurement.view_seed")), 200},
		{"person without it", "/open", token("iag.procurement", person()), 403},
		{"person elsewhere", "/people", token("iag.procurement", person()), 200},
		{"nobody", "/open", "", 401},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}
