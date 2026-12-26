package handlers

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// acceptGrnService serves POST /grns/:id/accept {"from","to"}. There is no
// permission on the route: a requester often holds none here, and the repo
// decides who may sign (repo.AcceptService).
func (a *API) acceptGrnService(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	from, err1 := time.Parse("2006-01-02", strings.TrimSpace(body.From))
	to, err2 := time.Parse("2006-01-02", strings.TrimSpace(body.To))
	if err1 != nil || err2 != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from and to must be YYYY-MM-DD"})
		return
	}
	own := planScopeOf(c).own
	err := a.procurement.AcceptService(c.Request.Context(), c.Param("id"), repo.ServiceAcceptance{
		From: from, To: to, Actor: authActorEmail(c),
		OwnDept:      func(dept string) bool { return own[repo.CanonicalDeptCode(dept)] },
		MayAcceptAny: middleware.HasPerm(c, rbac.AcceptService),
	})
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

// reverseGrn reverses a posted receipt of services (plan P3): the order and
// budget go back, finance reverses the accrual, the receipt is kept as
// Reversed. Body: {"reason": "..."} (required).
func (a *API) reverseGrn(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	g, err := a.procurement.ReverseServiceReceipt(c.Request.Context(), c.Param("id"), body.Reason, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, g)
}
