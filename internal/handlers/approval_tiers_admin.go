package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/repo"
)

// listPOApprovalTiers returns the purchase-order approval bands
// (GET /purchase-orders/approval-tiers), the PO twin of
// GET /requisitions/approval-tiers.
func (a *API) listPOApprovalTiers(c *gin.Context) {
	a.writeApprovalTiers(c, "purchase-order")
}

// getApprovalTiers returns one matrix (GET /admin/approval-tiers/:kind,
// kind = requisition | purchase-order).
func (a *API) getApprovalTiers(c *gin.Context) {
	a.writeApprovalTiers(c, strings.TrimSpace(c.Param("kind")))
}

func (a *API) writeApprovalTiers(c *gin.Context, kind string) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	tiers, err := a.procurement.ListApprovalTiersFor(c.Request.Context(), kind)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, tiers)
}

type putApprovalTiersBody struct {
	Tiers []repo.ApprovalTier `json:"tiers"`
}

// putApprovalTiers replaces a matrix (PUT /admin/approval-tiers/:kind,
// perm procurement.manage_approval_chains). Body: {tiers: [{label, minAmount,
// requiredPerm}]}; tiers are renumbered by lower bound and ceilings derived.
func (a *API) putApprovalTiers(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body putApprovalTiersBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tiers, err := a.procurement.ReplaceApprovalTiers(c.Request.Context(), strings.TrimSpace(c.Param("kind")), body.Tiers)
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, tiers)
}
