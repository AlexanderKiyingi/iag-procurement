package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
)

// PortalMe returns the vendor profile linked to the authenticated portal user.
func (a *API) PortalMe(c *gin.Context) {
	uid, ok := middleware.UserID(c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "portal user not linked"})
		return
	}
	var vendor struct {
		ID       string  `json:"id"`
		Name     string  `json:"name"`
		Category string  `json:"category"`
		Country  string  `json:"country"`
		Contact  string  `json:"contact"`
		Email    string  `json:"email"`
		PartyID  *string `json:"partyId"`
	}
	err := a.pool.QueryRow(c.Request.Context(), `
		SELECT id, name, category, country, contact, email, party_id::text
		FROM vendors WHERE platform_user_id = $1::uuid`, uid).Scan(
		&vendor.ID, &vendor.Name, &vendor.Category, &vendor.Country,
		&vendor.Contact, &vendor.Email, &vendor.PartyID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "vendor profile not linked"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": vendor})
}
