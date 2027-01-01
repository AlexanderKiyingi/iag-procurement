package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// Landed costs: freight, duty and the like, added to the value of goods already
// received. Whoever records receipts may draw one up; posting and cancelling
// change what stock is worth, so they need the right to change a receipt.

func (a *API) landedCostReads(g *gin.RouterGroup) {
	g.GET("/landed-costs", a.listLandedCosts)
	g.GET("/landed-costs/:id", a.getLandedCost)
}

func (a *API) landedCostWrites(g *gin.RouterGroup) {
	add, change := middleware.RequirePermission(rbac.AddGrn), middleware.RequirePermission(rbac.ChangeGrn)
	g.POST("/landed-costs", add, a.landedCostsOn, a.postLandedCost)
	g.PUT("/landed-costs/:id", add, a.landedCostsOn, a.putLandedCost)
	g.POST("/landed-costs/:id/post", change, a.landedCostsOn, a.confirmLandedCost)
	// Switching the feature off must not strand one that is already posted.
	g.POST("/landed-costs/:id/cancel", change, a.cancelLandedCost)
}

// landedCostsOn refuses while PROCUREMENT_LANDED_COSTS is off.
func (a *API) landedCostsOn(c *gin.Context) {
	if a.cfg == nil || !a.cfg.LandedCosts {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "landed costs are switched off"})
	}
}

func (a *API) landedRepo(c *gin.Context) *repo.Procurement {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement not configured"})
	}
	return a.procurement
}

func (a *API) listLandedCosts(c *gin.Context) {
	p := a.landedRepo(c)
	if p == nil {
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	rows, err := p.ListLandedCosts(c.Request.Context(), c.Query("status"), c.Query("grnId"), limit, offset)
	if !mapProcurementErr(c, err) {
		c.JSON(http.StatusOK, rows)
	}
}

func (a *API) getLandedCost(c *gin.Context) {
	if p := a.landedRepo(c); p != nil {
		row, err := p.GetLandedCost(c.Request.Context(), c.Param("id"))
		if !mapProcurementErr(c, err) {
			c.JSON(http.StatusOK, row)
		}
	}
}

func (a *API) postLandedCost(c *gin.Context) {
	a.saveLandedCost(c, http.StatusCreated, func(p *repo.Procurement, in repo.LandedCostInput) (*repo.LandedCost, error) {
		return p.CreateLandedCost(c.Request.Context(), in, authActorEmail(c))
	})
}

func (a *API) putLandedCost(c *gin.Context) {
	a.saveLandedCost(c, http.StatusOK, func(p *repo.Procurement, in repo.LandedCostInput) (*repo.LandedCost, error) {
		return p.UpdateLandedCost(c.Request.Context(), c.Param("id"), in, authActorEmail(c))
	})
}

func (a *API) saveLandedCost(c *gin.Context, status int, save func(*repo.Procurement, repo.LandedCostInput) (*repo.LandedCost, error)) {
	p := a.landedRepo(c)
	if p == nil {
		return
	}
	var in repo.LandedCostInput
	if err := bindJSONCoerced(c, &in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := save(p, in)
	if !mapProcurementErr(c, err) {
		c.JSON(status, row)
	}
}

func (a *API) confirmLandedCost(c *gin.Context) {
	if p := a.landedRepo(c); p != nil {
		row, err := p.PostLandedCost(c.Request.Context(), c.Param("id"), authActorEmail(c))
		if !mapProcurementErr(c, err) {
			c.JSON(http.StatusOK, row)
		}
	}
}

func (a *API) cancelLandedCost(c *gin.Context) {
	p := a.landedRepo(c)
	if p == nil {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&body); err != nil && c.Request.ContentLength > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the request could not be read"})
		return
	}
	row, err := p.CancelLandedCost(c.Request.Context(), c.Param("id"), body.Reason, authActorEmail(c))
	if !mapProcurementErr(c, err) {
		c.JSON(http.StatusOK, row)
	}
}
