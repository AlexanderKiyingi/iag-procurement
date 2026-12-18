package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// fleetFuelBackfill handles GET /admin/fleet-fuel/backfill: how many past fleet
// fuel requests were back-filled, by status, and the ones where something could
// not be done (spend not booked because the month had no open FLEET budget,
// hold refused), so someone can fix the budget and book them by hand.
func (a *API) fleetFuelBackfill(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	report, err := a.procurement.FleetFuelBackfill(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, report)
}
