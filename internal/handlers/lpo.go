package handlers

import (
	"mime"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
)

// signerName is the caller's name from their sign-in, for the signature they
// are about to write; "" when the token has none.
func signerName(c *gin.Context) string {
	if cl, ok := middleware.PlatformClaims(c); ok && cl != nil {
		return cl.Name
	}
	return ""
}

func sendPDF(c *gin.Context, name string, pdf []byte) {
	c.Header("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, "application/pdf", pdf)
}

// GET /purchase-orders/:id/lpo.pdf: the issued document, or the order as it
// stands, marked as a draft. :id is the id or the order number.
func (a *API) getLPO(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	name, pdf, err := a.procurement.OrderLPO(c.Request.Context(), c.Param("id"))
	if mapProcurementErr(c, err) {
		return
	}
	sendPDF(c, name, pdf)
}

const emailNotConnected = "Email is not connected, so nothing can be sent from here."

// GET /purchase-orders/:id/lpo -> {revision, issuedAt, to, test, blocked}
func (a *API) getLPOStatus(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	st, err := a.procurement.LPOStatus(c.Request.Context(), c.Param("id"))
	if mapProcurementErr(c, err) {
		return
	}
	if st.Blocked == "" && (a.notify == nil || !a.notify.EmailConnected()) {
		st.Blocked = emailNotConnected
	}
	c.JSON(http.StatusOK, st)
}

// POST /purchase-orders/:id/lpo/email queues the issued document for the
// supplier -> {message, to, test}. 409 says why it cannot go.
func (a *API) emailLPO(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	if a.notify == nil || !a.notify.EmailConnected() {
		c.JSON(http.StatusConflict, gin.H{"error": emailNotConnected})
		return
	}
	m, st, err := a.procurement.EmailLPO(c.Request.Context(), c.Param("id"), authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusCreated, gin.H{"message": m, "to": st.To, "test": st.Test})
}

// PortalLPO is the supplier's own issued order as a PDF.
func (a *API) PortalLPO(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	name, pdf, err := a.procurement.PortalLPO(c.Request.Context(), vendorID, strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return
	}
	sendPDF(c, name, pdf)
}
