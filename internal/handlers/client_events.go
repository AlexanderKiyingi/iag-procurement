package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/repo"
)

type clientEventBody struct {
	Action string `json:"action"`
	Target string `json:"target"`
	Detail string `json:"detail"`
}

// postClientEvent records a failure the frontend saw (a save it could not
// deliver, a write the deployment has nowhere to put) in the audit log.
// Any signed-in caller may report one; the actor comes from the token, never
// the body, and only client.* actions in repo.ClientEventActions are taken.
// Repeats within a short window are merged, answered 200 with recorded:false.
func (a *API) postClientEvent(c *gin.Context) {
	var body clientEventBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "JSON object body required"})
		return
	}
	if !repo.ClientEventActions[strings.TrimSpace(body.Action)] || strings.TrimSpace(body.Target) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "action must be a client event and target is required"})
		return
	}
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "repository unavailable"})
		return
	}
	recorded, err := a.procurement.RecordClientEvent(c.Request.Context(), authActorEmail(c), repo.ClientEvent{
		Action: body.Action,
		Target: body.Target,
		Detail: body.Detail,
	})
	if mapProcurementErr(c, err) {
		return
	}
	status := http.StatusOK
	if recorded {
		status = http.StatusCreated
	}
	c.JSON(status, gin.H{"recorded": recorded})
}
