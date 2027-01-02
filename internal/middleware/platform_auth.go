// Package middleware: platform_auth implements Bearer+aud authentication for
// inbound platform requests. The gateway-header trust path (X-IAG-* +
// GATEWAY_INTERNAL_SECRET) has been removed. Procurement also supports a
// "legacy" mode (local DB-backed users via iam.Service); that path lives in
// auth.go and is independent of this file.
package middleware

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/alvor-technologies/iag-authclient"
	"iag-procurement/backend/internal/ctxkeys"
)

type PlatformAuth struct {
	authMode string
	verifier *authclient.Verifier
}

type PlatformAuthOptions struct {
	// Mode is "jwt" (Bearer+aud) or "legacy" (local iam.Service handles auth
	// via auth.go; this middleware is a no-op for legacy callers).
	Mode     string
	Verifier *authclient.Verifier
}

func NewPlatformAuth(opts PlatformAuthOptions) *PlatformAuth {
	return &PlatformAuth{
		authMode: opts.Mode,
		verifier: opts.Verifier,
	}
}

// SetAuthMode pins the active auth mode on the Gin context so audit /
// permission helpers can branch between legacy and platform principals.
func SetAuthMode(c *gin.Context, mode string) {
	c.Set(ctxkeys.AuthMode, mode)
}

func AuthMode(c *gin.Context) string {
	v, _ := c.Get(ctxkeys.AuthMode)
	s, _ := v.(string)
	return s
}

func isPublicProbePath(path string) bool {
	switch path {
	case "/health", "/healthz", "/ready":
		return true
	default:
		return false
	}
}

func (m *PlatformAuth) AttachPrincipal() gin.HandlerFunc {
	return func(c *gin.Context) {
		SetAuthMode(c, m.authMode)
		if isPublicProbePath(c.Request.URL.Path) {
			c.Next()
			return
		}
		if m.authMode == "jwt" {
			m.fromJWT(c)
			return
		}
		// "legacy" and any other mode: skip platform Bearer verification —
		// auth.go's JWTAuth handles legacy callers separately.
		c.Next()
	}
}

func (m *PlatformAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		mode := AuthMode(c)
		if mode == "legacy" || mode == "" {
			c.Next()
			return
		}
		if _, ok := UserID(c); !ok {
			apierr.Unauthorized(c, "authentication required")
			return
		}
		c.Next()
	}
}

// RequireServiceOrPermission lets in another platform service, or a signed-in
// person holding code. Service tokens carry no procurement permissions, only
// the fact that they are a service and that the token was made for procurement.
// With clients named, only those services are let in.
func (m *PlatformAuth) RequireServiceOrPermission(code string, clients ...string) gin.HandlerFunc {
	return m.RequireServiceOrAnyPermission([]string{code}, clients...)
}

// RequireServiceOrAnyPermission is RequireServiceOrPermission for a person
// holding any one of codes.
func (m *PlatformAuth) RequireServiceOrAnyPermission(codes []string, clients ...string) gin.HandlerFunc {
	perm := RequireAnyPermission(codes...)
	return func(c *gin.Context) {
		if claims, ok := PlatformClaims(c); ok && claims.IsService() && (len(clients) == 0 || slices.Contains(clients, claims.ClientID)) {
			c.Next()
			return
		}
		// RequireAuth may not be called from here: it runs the rest of the chain
		// itself, so the data would be sent before perm could refuse.
		if _, ok := UserID(c); !ok && AuthMode(c) != "legacy" && AuthMode(c) != "" {
			apierr.Unauthorized(c, "authentication required")
			return
		}
		perm(c)
	}
}

func (m *PlatformAuth) fromJWT(c *gin.Context) {
	if m.verifier == nil {
		apierr.Write(c, http.StatusServiceUnavailable, apierr.CodeServiceUnavailable, "JWT verifier not configured")
		return
	}
	tokenStr := bearerToken(c)
	if tokenStr == "" {
		c.Next()
		return
	}
	claims, userID, err := m.verifier.Verify(tokenStr)
	if err != nil {
		apierr.Unauthorized(c, "invalid or expired token")
		return
	}
	setPrincipal(c, userID, claims, claims.Permissions)
	c.Next()
}

func setPrincipal(c *gin.Context, userID uuid.UUID, claims *authclient.Claims, perms []string) {
	// A service has no user id, so RequireAuth still refuses it everywhere. A
	// route opens to services only through RequireServiceOrPermission.
	if !claims.IsService() {
		c.Set(ctxkeys.UserID, userID)
	}
	c.Set(ctxkeys.Claims, claims)
	c.Set(ctxkeys.Permissions, perms)
	c.Set(CtxEmail, claims.Email)
	c.Set(CtxSuper, claims.IsSuperuser)
	c.Set(CtxPerms, perms)
}

func UserID(c *gin.Context) (uuid.UUID, bool) {
	v, ok := c.Get(ctxkeys.UserID)
	if !ok {
		return uuid.Nil, false
	}
	id, ok := v.(uuid.UUID)
	return id, ok
}

func PlatformClaims(c *gin.Context) (*authclient.Claims, bool) {
	v, ok := c.Get(ctxkeys.Claims)
	if !ok {
		return nil, false
	}
	cl, ok := v.(*authclient.Claims)
	return cl, ok
}

func PlatformPermissions(c *gin.Context) []string {
	v, ok := c.Get(ctxkeys.Permissions)
	if !ok {
		return nil
	}
	list, _ := v.([]string)
	return list
}

func bearerToken(c *gin.Context) string {
	if q := strings.TrimSpace(c.Query("token")); q != "" {
		return q
	}
	header := c.GetHeader("Authorization")
	if strings.HasPrefix(header, "Bearer ") {
		return strings.TrimPrefix(header, "Bearer ")
	}
	return ""
}

// VerifyBearerToken validates a raw JWT (reserved for future WebSocket use).
func (m *PlatformAuth) VerifyBearerToken(tokenStr string) (uuid.UUID, *authclient.Claims, error) {
	if m.verifier == nil {
		return uuid.Nil, nil, fmt.Errorf("jwt verifier not configured")
	}
	claims, userID, err := m.verifier.Verify(tokenStr)
	if err != nil {
		return uuid.Nil, nil, err
	}
	return userID, claims, nil
}
