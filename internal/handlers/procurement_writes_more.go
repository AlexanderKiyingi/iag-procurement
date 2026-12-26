package handlers

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/repo"
)

type postVendorBody struct {
	Name     string  `json:"name" binding:"required"`
	Logo     string  `json:"logo"`
	Category string  `json:"category"`
	Contact  string  `json:"contact"`
	Email    string  `json:"email"`
	Phone    string  `json:"phone"`
	Country  string  `json:"country"`
	Terms    string  `json:"terms"`
	Rating   float64 `json:"rating"`
	Status   string  `json:"status"`
}

func (a *API) postVendor(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postVendorBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.CreateVendor(c.Request.Context(),
		strings.TrimSpace(body.Name), strings.TrimSpace(body.Logo), strings.TrimSpace(body.Category),
		strings.TrimSpace(body.Contact), strings.TrimSpace(body.Email), strings.TrimSpace(body.Phone),
		strings.TrimSpace(body.Country), strings.TrimSpace(body.Terms), body.Rating, strings.TrimSpace(body.Status),
		authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

type postItemBody struct {
	SKU               string  `json:"sku" binding:"required"`
	Name              string  `json:"name" binding:"required"`
	Category          string  `json:"category"`
	Uom               string  `json:"uom"`
	Stock             float64 `json:"stock"`
	Reorder           float64 `json:"reorder"`
	LastPrice         float64 `json:"lastPrice"`
	Currency          string  `json:"currency"`
	PreferredVendorID string  `json:"preferredVendorId"`
	// Caller-owned extension bag (migration 030). Stored and returned; never
	// read here. It is what lets a catalogue client keep the columns that are
	// its own concern — a sales account, a sell price — instead of losing them.
	Attrs json.RawMessage `json:"attrs"`
}

func (a *API) postItem(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postItemBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.CreateItem(c.Request.Context(),
		body.SKU, body.Name, strings.TrimSpace(body.Category), strings.TrimSpace(body.Uom),
		body.Stock, body.Reorder, body.LastPrice, strings.TrimSpace(body.Currency),
		body.PreferredVendorID, body.Attrs,
		authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

type postBudgetBody struct {
	Code      string  `json:"code" binding:"required"`
	Period    string  `json:"period"`
	Allocated float64 `json:"allocated"`
	Dept      string  `json:"dept"`
}

const budgetsFromFinanceMsg = "Budgets are made in Finance; they appear here once approved."

func (a *API) postBudget(c *gin.Context) {
	if a.cfg != nil && a.cfg.BudgetsFromFinance {
		c.JSON(http.StatusConflict, gin.H{"error": budgetsFromFinanceMsg, "code": "budgets_from_finance"})
		return
	}
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postBudgetBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	dept, ok := a.checkDepartment(c, body.Dept)
	if !ok {
		return
	}
	body.Dept = dept
	row, err := a.procurement.CreateBudget(c.Request.Context(),
		strings.TrimSpace(body.Code), strings.TrimSpace(body.Period), body.Allocated, strings.TrimSpace(body.Dept),
		authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

type rfqLineBody struct {
	ItemID      string  `json:"itemId"`
	Description string  `json:"description"`
	Qty         float64 `json:"qty"`
	UOM         string  `json:"uom"`
	Service     bool    `json:"service"`
}

func rfqLineInputs(in []rfqLineBody) []repo.RfqLineInput {
	out := make([]repo.RfqLineInput, 0, len(in))
	for _, l := range in {
		out = append(out, repo.RfqLineInput{ItemID: l.ItemID, Description: l.Description, Qty: l.Qty, UOM: l.UOM, Service: l.Service})
	}
	return out
}

type postRfqBody struct {
	Title            string        `json:"title" binding:"required"`
	DueDate          string        `json:"dueDate"`
	InvitedVendorIDs []string      `json:"invitedVendorIds"`
	RequisitionID    string        `json:"requisitionId"` // required: an approved requisition
	Lines            []rfqLineBody `json:"lines"`
	Sealed           *bool         `json:"sealed"` // default true
}

func (a *API) postRfq(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postRfqBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	due, err := parseOptionalDay("2006-01-02", body.DueDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "dueDate must be YYYY-MM-DD"})
		return
	}
	row, err := a.procurement.CreateRfq(c.Request.Context(), repo.RfqInput{
		Title: body.Title, DueDate: due, Invited: body.InvitedVendorIDs, RequisitionID: body.RequisitionID,
		Lines: rfqLineInputs(body.Lines), Sealed: body.Sealed,
	}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

type postGrnBody struct {
	VendorID        string           `json:"vendorId" binding:"required"`
	PoID            *string          `json:"poId"`
	ReceivedBy      string           `json:"receivedBy"`
	Status          string           `json:"status"` // defaults to Draft
	ReceivedDate    string           `json:"receivedDate"`
	Lines           []models.GrnLine `json:"lines"`
	QualityCritical bool             `json:"qualityCritical"`
	QCStatus        string           `json:"qcStatus"`
	Warehouse       string           `json:"warehouse"`
	Notes           string           `json:"notes"`
	// DeliveryNoteID receives a supplier's delivery note (migration 047);
	// with no lines the receipt takes the note's lines at the order's prices.
	DeliveryNoteID string `json:"deliveryNoteId"`
}

func (a *API) postGrn(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postGrnBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	rd, err := parseOptionalDay("2006-01-02", body.ReceivedDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "receivedDate must be YYYY-MM-DD"})
		return
	}
	var poID *string
	if body.PoID != nil {
		s := strings.TrimSpace(*body.PoID)
		if s != "" {
			poID = &s
		}
	}
	row, err := a.procurement.CreateGrn(c.Request.Context(),
		strings.TrimSpace(body.VendorID), poID, strings.TrimSpace(body.ReceivedBy), strings.TrimSpace(body.Status),
		rd, body.Lines,
		body.QualityCritical, strings.TrimSpace(body.QCStatus), strings.TrimSpace(body.Warehouse), strings.TrimSpace(body.Notes),
		authActorEmail(c), repo.GrnExtras{DeliveryNoteID: strings.TrimSpace(body.DeliveryNoteID)})
	if mapProcurementErr(c, err) {
		return
	}
	// GRN-posted event (when status=="Posted") is enqueued transactionally by
	// the repo via the outbox; no post-commit emit here.
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

type postInvoiceBody struct {
	VendorID           string  `json:"vendorId" binding:"required"`
	PoID               *string `json:"poId"`
	Amount             float64 `json:"amount"`
	Currency           string  `json:"currency"`
	InvoiceDate        string  `json:"invoiceDate"`
	InvoiceNo          *string `json:"invoiceNo"`
	VarianceResolution string  `json:"varianceResolution"`
	DueDate            string  `json:"dueDate"`
	// Migration 041: carried to finance on approval.
	Quantity  *float64 `json:"quantity"`
	VatAmount float64  `json:"vatAmount"`
	TaxCode   string   `json:"taxCode"`
	// The supplier's EFRIS fiscal document number.
	EfrisNumber string `json:"efrisNumber"`
}

// invoicesInFinanceMsg is what a new invoice gets while bills are entered in
// Finance (PROCUREMENT_INVOICES_IN_FINANCE).
const invoicesInFinanceMsg = "Supplier bills are entered in Finance. Open Bills in the Finance app and choose From purchase order, or Direct bill."

func (a *API) postInvoice(c *gin.Context) {
	if a.cfg != nil && a.cfg.InvoicesInFinance {
		c.JSON(http.StatusConflict, gin.H{"error": invoicesInFinanceMsg, "code": "invoices_in_finance"})
		return
	}
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postInvoiceBody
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
	var poID *string
	if body.PoID != nil {
		s := strings.TrimSpace(*body.PoID)
		if s != "" {
			poID = &s
		}
	}
	row, err := a.procurement.CreateInvoice(c.Request.Context(),
		strings.TrimSpace(body.VendorID), poID, body.Amount, strings.TrimSpace(body.Currency),
		idate, body.InvoiceNo, strings.TrimSpace(body.VarianceResolution), due,
		repo.InvoiceTax{Quantity: body.Quantity, VatAmount: body.VatAmount, TaxCode: body.TaxCode, EfrisNumber: body.EfrisNumber}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	// invoice.received (finance AP) goes out on POST /invoices/:id/approve
	// (decision D5), not here.
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

type postContractBody struct {
	VendorID        string  `json:"vendorId" binding:"required"`
	Title           string  `json:"title" binding:"required"`
	StartDate       string  `json:"startDate"`
	EndDate         string  `json:"endDate"`
	Value           float64 `json:"value"`
	Currency        string  `json:"currency"`
	Status          string  `json:"status"`
	CommittedVolume float64 `json:"committedVolume"`
	Notes           string  `json:"notes"`
}

func (a *API) postContract(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postContractBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	sd, err := parseOptionalDay("2006-01-02", body.StartDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "startDate must be YYYY-MM-DD"})
		return
	}
	ed, err := parseOptionalDay("2006-01-02", body.EndDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "endDate must be YYYY-MM-DD"})
		return
	}
	row, err := a.procurement.CreateContract(c.Request.Context(),
		strings.TrimSpace(body.VendorID), strings.TrimSpace(body.Title), sd, ed, body.Value,
		strings.TrimSpace(body.Currency), strings.TrimSpace(body.Status), body.CommittedVolume, body.Notes, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}
