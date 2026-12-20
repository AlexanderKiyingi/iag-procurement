package handlers

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

func businessToday() time.Time {
	now := time.Now().In(kampala())
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

// getSpendReport serves GET /api/v1/reports/spend (definitions on
// repo.SpendInsight). from and to default to this year so far.
func (a *API) getSpendReport(c *gin.Context) {
	to := businessToday()
	from := time.Date(to.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	for _, q := range []struct {
		name string
		dest *time.Time
	}{{"from", &from}, {"to", &to}} {
		d, err := parseOptionalDay("2006-01-02", c.Query(q.name))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": q.name + " must be YYYY-MM-DD"})
			return
		}
		if d != nil {
			*q.dest = *d
		}
	}
	if to.Before(from) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the end date is before the start date"})
		return
	}
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "reports require the database-backed store"})
		return
	}
	out, err := a.procurement.SpendInsight(c.Request.Context(), from, to)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, out)
}

// getSupplierScores serves GET /api/v1/reports/supplier-scores.
func (a *API) getSupplierScores(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "reports require the database-backed store"})
		return
	}
	out, err := a.procurement.SupplierScores(c.Request.Context(), businessToday())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, out)
}
