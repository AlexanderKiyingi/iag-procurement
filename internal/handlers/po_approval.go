package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
)

// requireAnyPOApprovalPerm gates the PO approve/reject routes on holding at
// least one purchase-order approval tier; which tier the caller may sign is
// decided in the repo against the configured bands.
func requireAnyPOApprovalPerm() gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, code := range []string{rbac.ApprovePurchaseOrderTier1, rbac.ApprovePurchaseOrderTier2, rbac.ApprovePurchaseOrderTier3} {
			if middleware.HasPerm(c, code) {
				c.Next()
				return
			}
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error":               "permission denied: " + rbac.ApprovePurchaseOrderTier1,
			"required_permission": rbac.ApprovePurchaseOrderTier1,
		})
	}
}

// approvePurchaseOrder signs the caller's tier; the PO becomes Approved once
// every required tier has signed.
func (a *API) approvePurchaseOrder(c *gin.Context) {
	a.decidePurchaseOrder(c, true)
}

// rejectPurchaseOrder rejects a pending PO and releases its encumbrance.
func (a *API) rejectPurchaseOrder(c *gin.Context) {
	a.decidePurchaseOrder(c, false)
}

func (a *API) decidePurchaseOrder(c *gin.Context, approve bool) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body approvalBody
	if !bindOptionalNote(c, &body) {
		return
	}
	hasPerm := func(code string) bool { return middleware.HasPerm(c, code) }
	id := strings.TrimSpace(c.Param("id"))
	fn := a.procurement.RejectPurchaseOrder
	if approve {
		fn = a.procurement.ApprovePurchaseOrder
	}
	po, approval, err := fn(c.Request.Context(), id, authActorEmail(c), hasPerm, strings.TrimSpace(body.Note))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{"purchaseOrder": po, "approval": approval})
}

// getPurchaseOrderApproval returns the PO's required tiers and signatures.
func (a *API) getPurchaseOrderApproval(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	approval, err := a.procurement.GetPOApproval(c.Request.Context(), strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, approval)
}
