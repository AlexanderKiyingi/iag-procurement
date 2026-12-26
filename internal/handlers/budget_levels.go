package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/repo"
)

// listBudgetControls serves GET /budgets/controls: the control levels Finance
// set (hard, warn or off, with tolerances) and the level used where it set
// none. Read-only here; Finance changes them.
func (a *API) listBudgetControls(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "budget controls require the database-backed store"})
		return
	}
	rows, def, err := a.procurement.ListBudgetControls(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"controls": rows, "defaultLevel": def})
}

// listBudgetOverruns serves GET /budgets/overruns?period=YYYY-MM: the latest
// overspend recorded per request or order, newest first.
func (a *API) listBudgetOverruns(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "budget overruns require the database-backed store"})
		return
	}
	period := strings.TrimSpace(c.Query("period"))
	if period != "" && !validPeriodLabel(period) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "period must be YYYY-MM"})
		return
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(c.Query("limit")))
	rows, err := a.procurement.ListBudgetOverruns(c.Request.Context(), period, nil, limit)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": rows, "defaultLevel": repo.DefaultBudgetLevel()})
}

func validPeriodLabel(s string) bool {
	if len(s) != 7 || s[4] != '-' {
		return false
	}
	y, err1 := strconv.Atoi(s[:4])
	m, err2 := strconv.Atoi(s[5:])
	return err1 == nil && err2 == nil && y >= 2000 && y <= 2100 && m >= 1 && m <= 12
}
