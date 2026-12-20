package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// supplierReturnReads registers the read routes of supplier returns and claim
// notes (plan 2.3, 2.4) on the group that needs procurement.view_seed.
func (a *API) supplierReturnReads(g *gin.RouterGroup) {
	g.GET("/supplier-returns", a.listSupplierReturns)
	g.GET("/supplier-returns/:id", a.getSupplierReturn)
	g.GET("/claim-notes", a.listClaimNotes)
}

// supplierReturnWrites registers the write routes.
func (a *API) supplierReturnWrites(g *gin.RouterGroup) {
	add := middleware.RequirePermission(rbac.AddSupplierReturn)
	g.POST("/supplier-returns", add, a.postSupplierReturn)
	g.PATCH("/supplier-returns/:id", add, a.patchSupplierReturn)
	g.POST("/supplier-returns/:id/approve", middleware.RequirePermission(rbac.ApproveSupplierReturn), a.returnAction("approve"))
	g.POST("/supplier-returns/:id/send", add, a.returnAction("send"))
	g.POST("/supplier-returns/:id/settle", add, a.returnAction("settle"))
	g.POST("/supplier-returns/:id/cancel", add, a.returnAction("cancel"))
	g.POST("/supplier-returns/:id/claim-notes", add, a.returnAction("claim"))
}

func (a *API) listSupplierReturns(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement not configured"})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	rows, err := a.procurement.ListSupplierReturns(c.Request.Context(), c.Query("status"), c.Query("grnId"), c.Query("poId"), limit, max(offset, 0))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, rows)
}

func (a *API) getSupplierReturn(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement not configured"})
		return
	}
	row, err := a.procurement.GetSupplierReturn(c.Request.Context(), c.Param("id"))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}

func (a *API) listClaimNotes(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement not configured"})
		return
	}
	rows, err := a.procurement.ListClaimNotes(c.Request.Context(), c.Query("invoiceId"), c.Query("vendorId"))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, rows)
}

func (a *API) postSupplierReturn(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body repo.SupplierReturnInput
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.CreateSupplierReturn(c.Request.Context(), body, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

func (a *API) patchSupplierReturn(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body repo.SupplierReturnPatch
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.UpdateSupplierReturn(c.Request.Context(), c.Param("id"), body, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

// returnAction is the handler of a state change on a return.
func (a *API) returnAction(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if a.procurement == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
			return
		}
		ctx, id, actor := c.Request.Context(), strings.TrimSpace(c.Param("id")), authActorEmail(c)
		var row *repo.SupplierReturn
		var err error
		switch action {
		case "approve":
			row, err = a.procurement.ApproveSupplierReturn(ctx, id, actor)
		case "send":
			row, err = a.procurement.SendSupplierReturn(ctx, id, actor)
		case "settle":
			row, err = a.procurement.SettleSupplierReturn(ctx, id, actor)
		case "cancel":
			row, err = a.procurement.CancelSupplierReturn(ctx, id, actor)
		case "claim":
			row, err = a.procurement.RaiseClaimNotes(ctx, id, actor)
		}
		if mapProcurementErr(c, err) {
			return
		}
		a.InvalidateSeedCache(ctx)
		c.JSON(http.StatusOK, row)
	}
}
