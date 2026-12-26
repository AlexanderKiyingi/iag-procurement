package handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/repo"
)

// Supplier self-service (frontend plan decision D3, migration 047). Portal
// routes resolve the caller's vendor from the token; nothing in a request
// body or query names the vendor.

// portalPage reads ?limit (1–200, default 50) and ?offset.
func portalPage(c *gin.Context) repo.PortalPage {
	var pg repo.PortalPage
	if n, err := strconv.Atoi(strings.TrimSpace(c.Query("limit"))); err == nil {
		pg.Limit = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(c.Query("offset"))); err == nil {
		pg.Offset = n
	}
	if pg.Limit <= 0 || pg.Limit > 200 {
		pg.Limit = 50
	}
	if pg.Offset < 0 {
		pg.Offset = 0
	}
	return pg
}

// pageOf trims the extra row the repo fetched and answers with hasMore.
func pageOf[T any](c *gin.Context, rows []T, pg repo.PortalPage) {
	more := len(rows) > pg.Limit
	if more {
		rows = rows[:pg.Limit]
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "limit": pg.Limit, "offset": pg.Offset, "hasMore": more})
}

// PortalPOs pages the linked vendor's orders, with lines, what is in transit,
// what is already invoiced and the supplier's acknowledgement.
func (a *API) PortalPOs(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	pg := portalPage(c)
	rows, err := a.procurement.ListPortalPOs(c.Request.Context(), vendorID, pg)
	if mapProcurementErr(c, err) {
		return
	}
	pageOf(c, rows, pg)
}

// PortalInvoices pages the linked vendor's invoices with payment status and
// review notes.
func (a *API) PortalInvoices(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	pg := portalPage(c)
	rows, err := a.procurement.ListPortalInvoices(c.Request.Context(), vendorID, pg)
	if mapProcurementErr(c, err) {
		return
	}
	pageOf(c, rows, pg)
}

type portalAckBody struct {
	Accept *bool  `json:"accept"`
	Note   string `json:"note"`
}

// PortalAcknowledgePO accepts or declines (with a reason) the vendor's order.
func (a *API) PortalAcknowledgePO(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	var body portalAckBody
	if err := bindJSONCoerced(c, &body); err != nil || body.Accept == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "send accept (true or false) and, to decline, a note"})
		return
	}
	po, err := a.procurement.AcknowledgePO(c.Request.Context(), vendorID, strings.TrimSpace(c.Param("id")), *body.Accept, body.Note, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, po)
}

type portalInvoiceBody struct {
	PoID        string  `json:"poId"`
	InvoiceNo   string  `json:"invoiceNo"`
	Amount      float64 `json:"amount"`
	VatAmount   float64 `json:"vatAmount"`
	EfrisNumber string  `json:"efrisNumber"`
	Currency    string  `json:"currency"`
	InvoiceDate string  `json:"invoiceDate"`
	DueDate     string  `json:"dueDate"`
	Note        string  `json:"note"`
}

// PortalSubmitInvoice submits the vendor's invoice against its own order.
func (a *API) PortalSubmitInvoice(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	var body portalInvoiceBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	idate, err := parseOptionalDay("2006-01-02", body.InvoiceDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invoiceDate must be YYYY-MM-DD"})
		return
	}
	due, err := parseOptionalDay("2006-01-02", body.DueDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "dueDate must be YYYY-MM-DD"})
		return
	}
	inv, err := a.procurement.SubmitSupplierInvoice(c.Request.Context(), vendorID, repo.SupplierInvoiceInput{
		PoID: body.PoID, InvoiceNo: body.InvoiceNo, Amount: body.Amount, VatAmount: body.VatAmount, EfrisNumber: body.EfrisNumber,
		Currency: body.Currency, InvoiceDate: idate, DueDate: due, Note: body.Note,
	}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, inv)
}

type portalDeliveryNoteBody struct {
	SupplierRef string                       `json:"supplierRef"`
	ShipDate    string                       `json:"shipDate"`
	Carrier     string                       `json:"carrier"`
	Tracking    string                       `json:"tracking"`
	Notes       string                       `json:"notes"`
	Lines       []repo.DeliveryNoteLineInput `json:"lines"`
}

// PortalSubmitDeliveryNote records a shipment against the vendor's order.
func (a *API) PortalSubmitDeliveryNote(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	var body portalDeliveryNoteBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ship, err := parseOptionalDay("2006-01-02", body.ShipDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "shipDate must be YYYY-MM-DD"})
		return
	}
	dn, err := a.procurement.SubmitDeliveryNote(c.Request.Context(), vendorID, strings.TrimSpace(c.Param("id")), repo.DeliveryNoteInput{
		SupplierRef: body.SupplierRef, ShipDate: ship, Carrier: body.Carrier, Tracking: body.Tracking,
		Notes: body.Notes, Lines: body.Lines,
	}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusCreated, dn)
}

// PortalDeliveryNotes pages the vendor's delivery notes (?poId optional).
func (a *API) PortalDeliveryNotes(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	pg := portalPage(c)
	rows, err := a.procurement.ListDeliveryNotes(c.Request.Context(), repo.DeliveryNoteFilter{
		VendorID: vendorID, PoID: c.Query("poId"), Limit: pg.Limit + 1, Offset: pg.Offset,
	})
	if mapProcurementErr(c, err) {
		return
	}
	pageOf(c, rows, pg)
}

// PortalWithdrawDeliveryNote takes back a note not yet received.
func (a *API) PortalWithdrawDeliveryNote(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	dn, err := a.procurement.WithdrawDeliveryNote(c.Request.Context(), vendorID, strings.TrimSpace(c.Param("id")), authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, dn)
}

// portalOwns answers 404 itself when the record is not the vendor's.
func (a *API) portalOwns(c *gin.Context, vendorID, ownerType, ownerRef string) bool {
	ok, err := a.procurement.PortalOwnsRecord(c.Request.Context(), vendorID, ownerType, ownerRef)
	if mapProcurementErr(c, err) {
		return false
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	}
	return ok
}

// PortalPostAttachment attaches a file to the vendor's own invoice, delivery
// note or quote. ownerRef is the record id.
func (a *API) PortalPostAttachment(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	if a.files == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "STORAGE_UNCONFIGURED", "message": "object storage is not configured"}})
		return
	}
	var req attachmentCreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "INVALID_BODY", "message": err.Error()}})
		return
	}
	req.OwnerType, req.OwnerRef, req.Filename = strings.TrimSpace(req.OwnerType), strings.TrimSpace(req.OwnerRef), strings.TrimSpace(req.Filename)
	if req.OwnerRef == "" || req.Filename == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "INVALID_BODY", "message": "ownerType, ownerRef and filename are required"}})
		return
	}
	if !a.portalOwns(c, vendorID, req.OwnerType, req.OwnerRef) {
		return
	}
	a.createAttachment(c, req)
}

// PortalListAttachments lists the attachments of one of the vendor's records.
func (a *API) PortalListAttachments(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	ownerType, ownerRef := strings.TrimSpace(c.Query("ownerType")), strings.TrimSpace(c.Query("ownerRef"))
	if ownerRef == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "INVALID_QUERY", "message": "ownerType and ownerRef are required"}})
		return
	}
	if !a.portalOwns(c, vendorID, ownerType, ownerRef) {
		return
	}
	a.writeAttachmentList(c, ownerRef, ownerType, false)
}

// PortalAttachmentURL gives a download URL for an attachment of one of the
// vendor's records; any other attachment is a 404.
func (a *API) PortalAttachmentURL(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	if a.files == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "STORAGE_UNCONFIGURED", "message": "object storage is not configured"}})
		return
	}
	a.writeAttachmentURL(c, c.Param("id"), false, func(ownerType, ownerRef string) bool {
		owns, err := a.procurement.PortalOwnsRecord(c.Request.Context(), vendorID, ownerType, ownerRef)
		return err == nil && owns
	})
}

type supplierInvoiceReviewBody struct {
	Note   string `json:"note"`
	Reason string `json:"reason"`
}

// acceptSupplierInvoice takes a supplier's invoice into the approval flow.
func (a *API) acceptSupplierInvoice(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body supplierInvoiceReviewBody
	_ = c.ShouldBindJSON(&body)
	inv, err := a.procurement.AcceptSupplierInvoice(c.Request.Context(), c.Param("id"), body.Note, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, inv)
}

// rejectSupplierInvoice returns a supplier's invoice with a reason.
func (a *API) rejectSupplierInvoice(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body supplierInvoiceReviewBody
	_ = c.ShouldBindJSON(&body)
	reason := body.Reason
	if strings.TrimSpace(reason) == "" {
		reason = body.Note
	}
	inv, err := a.procurement.RejectSupplierInvoice(c.Request.Context(), c.Param("id"), reason, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, inv)
}

// listDeliveryNotes is the buyer and storekeeper view (?poId, ?vendorId,
// ?status, ?limit, ?offset).
func (a *API) listDeliveryNotes(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "delivery notes require the database-backed store"})
		return
	}
	pg := portalPage(c)
	rows, err := a.procurement.ListDeliveryNotes(c.Request.Context(), repo.DeliveryNoteFilter{
		VendorID: c.Query("vendorId"), PoID: c.Query("poId"), Status: c.Query("status"), Limit: pg.Limit + 1, Offset: pg.Offset,
	})
	if mapProcurementErr(c, err) {
		return
	}
	pageOf(c, rows, pg)
}
