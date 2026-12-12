package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// getReportsSummary serves GET /api/v1/reports/summary?year=YYYY: the year's
// procurement figures, computed in SQL over the full tables (definitions on
// repo.ReportsSummary). year defaults to the current year in Africa/Kampala.
func (a *API) getReportsSummary(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "reports require the database-backed store"})
		return
	}
	now := time.Now().In(kampala())
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	year := now.Year()
	if s := strings.TrimSpace(c.Query("year")); s != "" {
		y, err := strconv.Atoi(s)
		if err != nil || len(s) != 4 || y < 1900 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "year must be YYYY"})
			return
		}
		year = y
	}
	out, err := a.procurement.ReportsSummary(c.Request.Context(), year, today)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, out)
}
