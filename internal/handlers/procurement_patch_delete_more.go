package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/repo"
)

type patchItemBody struct {
	SKU               *string  `json:"sku"`
	Name              *string  `json:"name"`
	Category          *string  `json:"category"`
	Uom               *string  `json:"uom"`
	Stock             *float64 `json:"stock"`
	Reorder           *float64 `json:"reorder"`
	LastPrice         *float64 `json:"lastPrice"`
	Currency          *string  `json:"currency"`
	PreferredVendorID *string  `json:"preferredVendorId"` // if present and empty: clear
	// Absent leaves the stored bag alone; present replaces it wholesale. See
	// the note on the UPDATE in the repo for why it is not merged.
	Attrs json.RawMessage `json:"attrs"`
}

// putItemOverReceipt sets how far over the ordered quantity one item may be
// received: {"pct": 5}, or {"pct": null} for the company setting.
func (a *API) putItemOverReceipt(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body struct {
		Pct *float64 `json:"pct"`
	}
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if mapProcurementErr(c, a.procurement.SetItemOverReceipt(c.Request.Context(), c.Param("id"), body.Pct, authActorEmail(c))) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

func (a *API) patchItem(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var body patchItemBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var pref *string
	if body.PreferredVendorID != nil {
		s := strings.TrimSpace(*body.PreferredVendorID)
		pref = &s // empty string signals clear
	}
	row, err := a.procurement.UpdateItem(
		c.Request.Context(),
		id,
		body.SKU, body.Name, body.Category, body.Uom,
		body.Stock, body.Reorder, body.LastPrice, body.Currency,
		pref, body.Attrs,
		authActorEmail(c),
	)
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deleteItem(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	err := a.procurement.DeleteItem(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

type patchBudgetBody struct {
	Code      *string  `json:"code"`
	Period    *string  `json:"period"`
	Allocated *float64 `json:"allocated"`
	Dept      *string  `json:"dept"`
}

func (a *API) patchBudget(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var body patchBudgetBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Dept != nil {
		dept, ok := a.checkDepartment(c, *body.Dept)
		if !ok {
			return
		}
		body.Dept = &dept
	}
	row, err := a.procurement.UpdateBudget(c.Request.Context(), id, body.Code, body.Period, body.Allocated, body.Dept, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deleteBudget(c *gin.Context) {
	if a.cfg != nil && a.cfg.BudgetsFromFinance {
		c.JSON(http.StatusConflict, gin.H{"error": budgetsFromFinanceMsg, "code": "budgets_from_finance"})
		return
	}
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	err := a.procurement.DeleteBudget(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

type patchRfqBody struct {
	Title            *string        `json:"title"`
	Status           *string        `json:"status"`
	DueDate          *string        `json:"dueDate"`          // if present and empty: clear
	WinnerVendorID   *string        `json:"winnerVendorId"`   // if present and empty: clear
	InvitedVendorIDs *[]string      `json:"invitedVendorIds"` // if present: replace entire list
	RequisitionID    *string        `json:"requisitionId"`    // must name an approved requisition
	Lines            *[]rfqLineBody `json:"lines"`            // if present: replace (409 once quoted)
	Sealed           *bool          `json:"sealed"`           // 409 once quoted
}

// validRfqStatuses is the allowed set for a PATCH status transition on an RFQ.
// "Awarded" is not in it: only POST /rfqs/:id/award may set it, because the
// award is what raises the PO and books the commitment. A PATCH to Awarded left
// an RFQ awarded with no PO and no winner check.
var validRfqStatuses = map[string]bool{
	// A draft is an RFQ not yet sent to its vendors; the procurement app's
	// "save as draft" writes exactly this word.
	"draft":     true,
	"open":      true,
	"closed":    true,
	"cancelled": true,
}

func (a *API) patchRfq(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var body patchRfqBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Status != nil && strings.EqualFold(strings.TrimSpace(*body.Status), "awarded") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "use POST /rfqs/:id/award"})
		return
	}
	if body.Status != nil && !validRfqStatuses[strings.ToLower(strings.TrimSpace(*body.Status))] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status; allowed: draft, open, closed, cancelled"})
		return
	}
	var duePtr **time.Time
	if body.DueDate != nil {
		s := strings.TrimSpace(*body.DueDate)
		if s == "" {
			var nilTime *time.Time
			duePtr = &nilTime
		} else {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "dueDate must be YYYY-MM-DD"})
				return
			}
			utc := t.UTC()
			tmp := &utc
			duePtr = &tmp
		}
	}
	var winner *string
	if body.WinnerVendorID != nil {
		s := strings.TrimSpace(*body.WinnerVendorID)
		winner = &s // empty clears
	}
	var reqID *string
	if body.RequisitionID != nil {
		s := strings.TrimSpace(*body.RequisitionID)
		reqID = &s
	}
	var lines *[]repo.RfqLineInput
	if body.Lines != nil {
		l := rfqLineInputs(*body.Lines)
		lines = &l
	}
	row, err := a.procurement.UpdateRfq(
		c.Request.Context(),
		id,
		body.Title,
		body.Status,
		duePtr,
		winner,
		body.InvitedVendorIDs,
		reqID,
		lines,
		body.Sealed,
		authActorEmail(c),
	)
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deleteRfq(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	err := a.procurement.DeleteRfq(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

type patchContractBody struct {
	VendorID        *string  `json:"vendorId"`
	Title           *string  `json:"title"`
	StartDate       *string  `json:"startDate"` // if present and empty: clear
	EndDate         *string  `json:"endDate"`   // if present and empty: clear
	Value           *float64 `json:"value"`
	Currency        *string  `json:"currency"`
	Status          *string  `json:"status"`
	CommittedVolume *float64 `json:"committedVolume"`
	Notes           *string  `json:"notes"`
}

func (a *API) patchContract(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var body patchContractBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var startPtr **time.Time
	if body.StartDate != nil {
		s := strings.TrimSpace(*body.StartDate)
		if s == "" {
			var nilTime *time.Time
			startPtr = &nilTime
		} else {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "startDate must be YYYY-MM-DD"})
				return
			}
			utc := t.UTC()
			tmp := &utc
			startPtr = &tmp
		}
	}
	var endPtr **time.Time
	if body.EndDate != nil {
		s := strings.TrimSpace(*body.EndDate)
		if s == "" {
			var nilTime *time.Time
			endPtr = &nilTime
		} else {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "endDate must be YYYY-MM-DD"})
				return
			}
			utc := t.UTC()
			tmp := &utc
			endPtr = &tmp
		}
	}
	row, err := a.procurement.UpdateContract(
		c.Request.Context(),
		id,
		body.VendorID,
		body.Title,
		startPtr,
		endPtr,
		body.Value,
		body.Currency,
		body.Status,
		body.CommittedVolume,
		body.Notes,
		authActorEmail(c),
	)
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deleteContract(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	err := a.procurement.DeleteContract(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

// patchInvoiceBody deliberately has no matchStatus: the three-way match is
// derived by the service on create and re-derived on approve, and a client
// that could write it could mark an unmatched invoice Matched.
type patchInvoiceBody struct {
	InvoiceNo          *string  `json:"invoiceNo"` // if present and empty: clear
	VendorID           *string  `json:"vendorId"`
	PoID               *string  `json:"poId"` // if present and empty: clear
	Amount             *float64 `json:"amount"`
	Currency           *string  `json:"currency"`
	Status             *string  `json:"status"`
	InvoiceDate        *string  `json:"invoiceDate"` // if present and empty: clear
	VarianceResolution *string  `json:"varianceResolution"`
	DueDate            *string  `json:"dueDate"` // if present and empty: clear
	Quantity           *float64 `json:"quantity"`
	VatAmount          *float64 `json:"vatAmount"`
	TaxCode            *string  `json:"taxCode"`
	EfrisNumber        *string  `json:"efrisNumber"`
}

// validInvoiceStatuses is the allowed set for a PATCH status transition on an
// invoice. approved and paid are listed because they are real statuses, but
// the handler refuses to set them here: approved is the approval route's job
// and paid is written by the finance payment writeback.
var validInvoiceStatuses = map[string]bool{
	"pending":          true,
	"pending approval": true,
	"approved":         true,
	"paid":             true,
	"disputed":         true,
	"rejected":         true,
	"cancelled":        true,
}

const invoiceStatusViaApprovalMsg = "invoice status is set by the approval route; approve via POST /invoices/{id}/approve (paid is recorded by the payment writeback)"

func (a *API) patchInvoice(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var body patchInvoiceBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*body.Status))
		if !validInvoiceStatuses[st] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status; allowed: pending, approved, paid, disputed, rejected, cancelled"})
			return
		}
		if st == "approved" || st == "paid" {
			c.JSON(http.StatusConflict, gin.H{"error": invoiceStatusViaApprovalMsg})
			return
		}
	}
	var po *string
	if body.PoID != nil {
		s := strings.TrimSpace(*body.PoID)
		po = &s // empty clears
	}
	var invNo *string
	if body.InvoiceNo != nil {
		s := strings.TrimSpace(*body.InvoiceNo)
		invNo = &s // empty clears
	}
	var datePtr **time.Time
	if body.InvoiceDate != nil {
		s := strings.TrimSpace(*body.InvoiceDate)
		if s == "" {
			var nilTime *time.Time
			datePtr = &nilTime
		} else {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invoiceDate must be YYYY-MM-DD"})
				return
			}
			utc := t.UTC()
			tmp := &utc
			datePtr = &tmp
		}
	}
	var duePtr **time.Time
	if body.DueDate != nil {
		s := strings.TrimSpace(*body.DueDate)
		if s == "" {
			var nilTime *time.Time
			duePtr = &nilTime
		} else {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "dueDate must be YYYY-MM-DD"})
				return
			}
			utc := t.UTC()
			tmp := &utc
			duePtr = &tmp
		}
	}
	row, err := a.procurement.UpdateInvoice(
		c.Request.Context(),
		id,
		invNo,
		body.VendorID,
		po,
		body.Amount,
		body.Currency,
		body.Status,
		nil, // matchStatus is derived by the service, never taken from a client
		datePtr,
		body.VarianceResolution,
		duePtr,
		repo.InvoiceTaxPatch{Quantity: body.Quantity, VatAmount: body.VatAmount, TaxCode: body.TaxCode, EfrisNumber: body.EfrisNumber},
		authActorEmail(c),
	)
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deleteInvoice(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	err := a.procurement.DeleteInvoice(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

type patchPoBody struct {
	VendorID      *string          `json:"vendorId"`
	Title         *string          `json:"title"`
	Currency      *string          `json:"currency"`
	Status        *string          `json:"status"`
	ExpectedDate  *string          `json:"expectedDate"` // if present and empty: clear
	BudgetID      *string          `json:"budgetId"`
	Items         *[]models.PoLine `json:"items"`         // if present: replace all lines and recompute total
	RequisitionID *string          `json:"requisitionId"` // if present and empty: clear
	// ContractOverrideReason goes with the permission to pass a contract's
	// price or value limit; see overrideContext.
	ContractOverrideReason string `json:"contractOverrideReason"`
	poPaymentTermsFields
}

// validPoStatuses is the allowed set for a PATCH status on a PO: the manual
// moves only. Approved/Rejected come from POST /purchase-orders/:id/approve and
// /reject, and receipt statuses are computed from goods receipts.
var validPoStatuses = map[string]bool{
	"draft":            true,
	"pending approval": true,
	"cancelled":        true,
}

// poActionStatuses are refused on PATCH with a pointer to the actions. The
// repo lets a PATCH that re-sends the PO's current status through, so a client
// saving the whole record is not refused.
var poActionStatuses = map[string]bool{
	"approved":           true,
	"rejected":           true,
	"received":           true,
	"partially received": true,
}

func (a *API) patchPurchaseOrder(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var body patchPoBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if body.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*body.Status))
		if !validPoStatuses[st] && !poActionStatuses[st] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status; allowed: Draft, Pending Approval, Cancelled"})
			return
		}
	}
	var exPtr **time.Time
	if body.ExpectedDate != nil {
		s := strings.TrimSpace(*body.ExpectedDate)
		if s == "" {
			var nilTime *time.Time
			exPtr = &nilTime
		} else {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "expectedDate must be YYYY-MM-DD"})
				return
			}
			utc := t.UTC()
			tmp := &utc
			exPtr = &tmp
		}
	}
	var reqID *string
	if body.RequisitionID != nil {
		s := strings.TrimSpace(*body.RequisitionID)
		reqID = &s // empty clears
	}
	ctx, ok := overrideContext(c, body.ContractOverrideReason)
	if !ok {
		return
	}
	row, err := a.procurement.UpdatePurchaseOrder(
		ctx,
		id,
		body.VendorID,
		body.Title,
		body.Currency,
		body.Status,
		exPtr,
		body.BudgetID,
		body.Items,
		reqID,
		authActorEmail(c),
		body.poPaymentTermsFields.toRepo(),
	)
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deletePurchaseOrder(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	err := a.procurement.DeletePurchaseOrder(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}

type patchGrnBody struct {
	PoID            *string           `json:"poId"` // if present and empty: clear
	VendorID        *string           `json:"vendorId"`
	ReceivedDate    *string           `json:"receivedDate"` // if present and empty: clear
	ReceivedBy      *string           `json:"receivedBy"`
	Status          *string           `json:"status"`
	Lines           *[]models.GrnLine `json:"lines"` // if present: replace all received lines
	QualityCritical *bool             `json:"qualityCritical"`
	QCStatus        *string           `json:"qcStatus"`
	Warehouse       *string           `json:"warehouse"`
	Notes           *string           `json:"notes"`
}

func (a *API) patchGrn(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var body patchGrnBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var po *string
	if body.PoID != nil {
		s := strings.TrimSpace(*body.PoID)
		po = &s
	}
	var datePtr **time.Time
	if body.ReceivedDate != nil {
		s := strings.TrimSpace(*body.ReceivedDate)
		if s == "" {
			var nilTime *time.Time
			datePtr = &nilTime
		} else {
			t, err := time.Parse("2006-01-02", s)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "receivedDate must be YYYY-MM-DD"})
				return
			}
			utc := t.UTC()
			tmp := &utc
			datePtr = &tmp
		}
	}
	row, err := a.procurement.UpdateGrn(
		c.Request.Context(),
		id,
		body.VendorID,
		po,
		datePtr,
		body.ReceivedBy,
		body.Status,
		body.Lines,
		body.QualityCritical,
		body.QCStatus,
		body.Warehouse,
		body.Notes,
		authActorEmail(c),
	)
	if mapProcurementErr(c, err) {
		return
	}
	// GRN-posted event (when the patch leaves status=="Posted") is enqueued
	// transactionally by the repo via the outbox; no post-commit emit here.
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, row)
}

func (a *API) deleteGrn(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	err := a.procurement.DeleteGrn(c.Request.Context(), id, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.Status(http.StatusNoContent)
}
