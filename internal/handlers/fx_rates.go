package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type postFXRateBody struct {
	Currency     string  `json:"currency" binding:"required"`
	BaseCurrency string  `json:"baseCurrency"` // default: platform base (UGX)
	Rate         float64 `json:"rate" binding:"required"`
	AsOfDate     string  `json:"asOfDate"` // YYYY-MM-DD, default today (UTC)
}

// listFXRates returns stored conversion rates used to put requisition / PO
// amounts into the base currency of budget envelopes.
func (a *API) listFXRates(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	rows, err := a.procurement.ListFXRates(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list fx rates"})
		return
	}
	c.JSON(http.StatusOK, rows)
}

// postFXRate stores (or replaces) the rate for currency→base on a date. Without
// a rate on file, approving a non-base requisition or PO is refused.
func (a *API) postFXRate(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postFXRateBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var asOf time.Time
	if s := strings.TrimSpace(body.AsOfDate); s != "" {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "asOfDate must be YYYY-MM-DD"})
			return
		}
		asOf = t
	}
	if err := a.procurement.UpsertFXRate(c.Request.Context(), body.Currency, body.BaseCurrency, body.Rate, asOf); mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusCreated, gin.H{"saved": true})
}

// deleteFXRate removes the rate for :currency on :asOfDate (YYYY-MM-DD);
// ?base= defaults to the platform base. To correct a rate, POST it again for
// the same date: that replaces it.
func (a *API) deleteFXRate(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	asOf, err := time.Parse("2006-01-02", strings.TrimSpace(c.Param("asOfDate")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "asOfDate must be YYYY-MM-DD"})
		return
	}
	if err := a.procurement.DeleteFXRate(c.Request.Context(), c.Param("currency"), c.Query("base"), asOf); mapProcurementErr(c, err) {
		return
	}
	c.Status(http.StatusNoContent)
}
