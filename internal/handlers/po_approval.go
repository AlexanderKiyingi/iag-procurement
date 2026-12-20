package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/repo"
)

// requireAnyPOApprovalPerm gates the PO approve/reject routes on holding at
// least one purchase-order approval tier. The permissions are read from
// purchase_order_approval_tiers, so a tier an administrator adds there is
// honoured without a code change; which tier the caller may sign is decided in
// the repo against the same bands.
func (a *API) requireAnyPOApprovalPerm() gin.HandlerFunc {
	return func(c *gin.Context) {
		if a.procurement == nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
			return
		}
		perms, err := a.procurement.POApprovalPerms(c.Request.Context())
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "load purchase order approval tiers"})
			return
		}
		for _, code := range perms {
			if middleware.HasPerm(c, code) {
				c.Next()
				return
			}
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error":                "permission denied: needs a purchase order approval tier (" + strings.Join(perms, ", ") + ")",
			"required_permissions": perms,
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
	po, approval, err := fn(repo.WithSignerName(c.Request.Context(), signerName(c)), id, authActorEmail(c), hasPerm, strings.TrimSpace(body.Note))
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
