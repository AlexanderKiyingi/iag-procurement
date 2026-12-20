package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
)

// GET /purchase-orders/:id/supplier-messages (also /rfqs/:id/… and /invoices/:id/…;
// :id is the id or the document number) -> {lastSentAt, messages: [{id, type,
// title, status, attempts, lastError, createdAt, sentAt, resendOf}]}.
func (a *API) supplierMessagesFor(subjectType string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !a.procurementReady(c) {
			return
		}
		out, err := a.procurement.ListSupplierMessages(c.Request.Context(), subjectType, c.Param("id"))
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

// POST /supplier-messages/:id/resend queues the same email again and answers
// with the new message. 409 while that kind of email is switched off or the
// earlier copy is still waiting to go.
func (a *API) resendSupplierMessage(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	kind, err := a.procurement.SupplierMessageSubject(c.Request.Context(), id)
	if mapProcurementErr(c, err) {
		return
	}
	need := map[string]string{"purchase_order": rbac.ChangePurchaseOrder, "rfq": rbac.ChangeRfq, "invoice": rbac.ChangeInvoice}[kind]
	if need == "" || !middleware.HasPerm(c, need) {
		c.JSON(http.StatusForbidden, gin.H{"error": "you cannot resend emails about this kind of record"})
		return
	}
	m, err := a.procurement.ResendSupplierMessage(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusCreated, m)
}
