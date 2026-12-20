package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// overrideContext marks the request's context as overriding a contract limit
// when the caller sent a reason and holds procurement.override_contract_limit.
// A reason from someone without it is refused with 403 (answered here, ok =
// false) rather than ignored, so the caller is not left guessing why the order
// was refused. With no reason the request is as it always was.
func overrideContext(c *gin.Context, reason string) (context.Context, bool) {
	ctx := c.Request.Context()
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ctx, true
	}
	if !middleware.HasPerm(c, rbac.OverrideContractLimit) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Going past a contract limit needs the override permission."})
		return ctx, false
	}
	return repo.WithContractOverride(ctx, reason), true
}

type contractLineBody struct {
	ItemID      *string  `json:"itemId"`
	Description *string  `json:"description"`
	Unit        *string  `json:"unit"`
	UnitPrice   *float64 `json:"unitPrice"`
	MaxQty      *float64 `json:"maxQty"` // 0 clears the limit
	ValidFrom   *string  `json:"validFrom"`
	ValidTo     *string  `json:"validTo"`
}

func (b contractLineBody) input() repo.ContractLineInput {
	return repo.ContractLineInput{ItemID: b.ItemID, Description: b.Description, Unit: b.Unit, UnitPrice: b.UnitPrice,
		MaxQty: b.MaxQty, ValidFrom: b.ValidFrom, ValidTo: b.ValidTo}
}

// listContractLines returns a contract's agreed prices.
func (a *API) listContractLines(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement not configured"})
		return
	}
	rows, err := a.procurement.ListContractLines(c.Request.Context(), c.Param("id"))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, rows)
}

func (a *API) postContractLine(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body contractLineBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.CreateContractLine(c.Request.Context(), c.Param("id"), body.input(), authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

func (a *API) patchContractLine(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body contractLineBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.UpdateContractLine(c.Request.Context(), c.Param("id"), c.Param("lineId"), body.input(), authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deleteContractLine(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	if mapProcurementErr(c, a.procurement.DeleteContractLine(c.Request.Context(), c.Param("id"), c.Param("lineId"), authActorEmail(c))) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}
