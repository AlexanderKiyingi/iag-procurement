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

// PortalPOs lists purchase orders for the linked vendor only.
func (a *API) PortalPOs(c *gin.Context) {
	uid, ok := middleware.UserID(c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "portal user not linked"})
		return
	}
	var vendorID string
	if err := a.pool.QueryRow(c.Request.Context(), `
		SELECT id FROM vendors WHERE platform_user_id = $1::uuid`, uid).Scan(&vendorID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "vendor profile not linked"})
		return
	}
	rows, err := a.pool.Query(c.Request.Context(), `
		SELECT id::text, COALESCE(doc_no, ''), title, total, currency, status, payment_status, COALESCE(created_at::text, ''),
		       COALESCE(expected_date::text, '')
		FROM purchase_orders WHERE vendor_id = $1 ORDER BY created_at DESC LIMIT 50`, vendorID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list POs"})
		return
	}
	defer rows.Close()
	type po struct {
		ID            string  `json:"id"`
		DocNo         string  `json:"docNo"`
		Title         string  `json:"title"`
		Total         float64 `json:"total"`
		Currency      string  `json:"currency"`
		Status        string  `json:"status"`
		PaymentStatus string  `json:"paymentStatus"`
		CreatedAt     string  `json:"createdAt"`
		ExpectedDate  string  `json:"expectedDate"`
	}
	list := []po{}
	for rows.Next() {
		var p po
		if err := rows.Scan(&p.ID, &p.DocNo, &p.Title, &p.Total, &p.Currency, &p.Status, &p.PaymentStatus, &p.CreatedAt, &p.ExpectedDate); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		list = append(list, p)
	}
	c.JSON(http.StatusOK, gin.H{"data": list})
}

// PortalInvoices lists invoices for the linked vendor only.
func (a *API) PortalInvoices(c *gin.Context) {
	uid, ok := middleware.UserID(c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "portal user not linked"})
		return
	}
	var vendorID string
	if err := a.pool.QueryRow(c.Request.Context(), `
		SELECT id FROM vendors WHERE platform_user_id = $1::uuid`, uid).Scan(&vendorID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "vendor profile not linked"})
		return
	}
	rows, err := a.pool.Query(c.Request.Context(), `
		SELECT i.id::text, COALESCE(i.invoice_no, ''), i.amount, i.amount_paid, i.currency, i.status, i.match_status,
		       COALESCE(i.invoice_date::text, ''), COALESCE(i.due_date::text, ''), COALESCE(i.po_id::text, ''), COALESCE(po.doc_no, '')
		FROM invoices i LEFT JOIN purchase_orders po ON po.id = i.po_id
		WHERE i.vendor_id = $1 ORDER BY i.invoice_date DESC LIMIT 50`, vendorID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list invoices"})
		return
	}
	defer rows.Close()
	// docNo is the invoice number (invoices have no separate doc_no); total
	// repeats amount for the portal UI.
	type inv struct {
		ID          string  `json:"id"`
		DocNo       string  `json:"docNo"`
		InvoiceNo   string  `json:"invoiceNo"`
		Amount      float64 `json:"amount"`
		Total       float64 `json:"total"`
		AmountPaid  float64 `json:"amountPaid"`
		Currency    string  `json:"currency"`
		Status      string  `json:"status"`
		MatchStatus string  `json:"matchStatus"`
		InvoiceDate string  `json:"invoiceDate"`
		DueDate     string  `json:"dueDate"`
		PoID        string  `json:"poId"`
		PoDocNo     string  `json:"poDocNo"`
	}
	list := []inv{}
	for rows.Next() {
		var i inv
		if err := rows.Scan(&i.ID, &i.InvoiceNo, &i.Amount, &i.AmountPaid, &i.Currency, &i.Status, &i.MatchStatus,
			&i.InvoiceDate, &i.DueDate, &i.PoID, &i.PoDocNo); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		i.DocNo, i.Total = i.InvoiceNo, i.Amount
		list = append(list, i)
	}
	c.JSON(http.StatusOK, gin.H{"data": list})
}
