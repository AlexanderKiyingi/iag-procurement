package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/repo"
)

// listRfqQuotes returns the quotes for an RFQ. On a sealed RFQ before its due
// date the prices are null and sealedUntil is set.
func (a *API) listRfqQuotes(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	rows, err := a.procurement.ListRfqQuotes(c.Request.Context(), strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, rows)
}

// getRfq returns one RFQ with its lines.
func (a *API) getRfq(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	row, err := a.procurement.GetRfq(c.Request.Context(), strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}

type quoteLineBody struct {
	RfqLineID    string  `json:"rfqLineId"`
	UnitPrice    float64 `json:"unitPrice"`
	Qty          float64 `json:"qty"`
	LeadTimeDays *int    `json:"leadTimeDays"`
	NoBid        bool    `json:"noBid"`
}

func quoteLineInputs(in []quoteLineBody) []repo.QuoteLineInput {
	out := make([]repo.QuoteLineInput, 0, len(in))
	for _, l := range in {
		out = append(out, repo.QuoteLineInput{RfqLineID: l.RfqLineID, UnitPrice: l.UnitPrice, Qty: l.Qty, LeadTimeDays: l.LeadTimeDays, NoBid: l.NoBid})
	}
	return out
}

type postRfqQuoteBody struct {
	VendorID string `json:"vendorId" binding:"required"`
	// Amount is read only for a legacy RFQ without lines; otherwise the
	// amount is derived from the lines.
	Amount   float64         `json:"amount"`
	Currency string          `json:"currency"`
	Notes    string          `json:"notes"`
	Lines    []quoteLineBody `json:"lines"`
}

// postRfqQuote records a buyer-entered quote against an open RFQ.
func (a *API) postRfqQuote(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postRfqQuoteBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.CreateRfqQuote(c.Request.Context(), strings.TrimSpace(c.Param("id")), repo.QuoteInput{
		VendorID: body.VendorID, Currency: body.Currency, Notes: body.Notes, Amount: body.Amount, Lines: quoteLineInputs(body.Lines),
	}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	// Recording a quote writes an audit entry, and audit entries are part of the
	// cached seed payload - so without this the audit trail lags a quote by the
	// cache TTL.
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, row)
}

// getRfqEvaluation compares the quotes on an RFQ (409 while sealed).
func (a *API) getRfqEvaluation(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	row, err := a.procurement.EvaluateRfq(c.Request.Context(), strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}

type awardRfqBody struct {
	QuoteID       string `json:"quoteId"`
	VendorID      string `json:"vendorId"`
	Justification string `json:"justification"`
	BudgetID      string `json:"budgetId"`
	ExpectedDate  string `json:"expectedDate"`
	// ContractID (optional) places the order the award raises against a
	// supplier contract; ContractOverrideReason as on a purchase order.
	ContractID             string `json:"contractId"`
	ContractOverrideReason string `json:"contractOverrideReason"`
	// Optional; copied onto the PO the award raises.
	poPaymentTermsFields
}

// awardRfq awards a winning quote and returns the purchase order it raised.
func (a *API) awardRfq(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body awardRfqBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ex, err := parseOptionalDay("2006-01-02", body.ExpectedDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expectedDate must be YYYY-MM-DD"})
		return
	}
	ctx, ok := overrideContext(c, body.ContractOverrideReason)
	if !ok {
		return
	}
	ctx = repo.WithAwardOptions(ctx, repo.AwardOptions{ContractID: body.ContractID})
	po, err := a.procurement.AwardRfq(
		ctx,
		strings.TrimSpace(c.Param("id")),
		strings.TrimSpace(body.QuoteID),
		strings.TrimSpace(body.VendorID),
		body.Justification,
		strings.TrimSpace(body.BudgetID),
		ex,
		authActorEmail(c),
		body.poPaymentTermsFields.toRepo(),
	)
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, po)
}

// portalVendor resolves the caller's linked vendor, answering 403/404 itself.
func (a *API) portalVendor(c *gin.Context) (string, bool) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "portal requires the database-backed store"})
		return "", false
	}
	uid, ok := middleware.UserID(c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": "portal user not linked"})
		return "", false
	}
	id, err := a.procurement.PortalVendorID(c.Request.Context(), uid.String())
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "vendor profile not linked"})
		return "", false
	}
	return id, true
}

// PortalRfqs lists the RFQs the caller's vendor is invited to.
func (a *API) PortalRfqs(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	rows, err := a.procurement.ListPortalRfqs(c.Request.Context(), vendorID)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rows})
}

// PortalRfq returns one RFQ for an invited vendor (403 otherwise).
func (a *API) PortalRfq(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	row, err := a.procurement.GetPortalRfq(c.Request.Context(), vendorID, strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": row})
}

type portalQuoteBody struct {
	Currency string          `json:"currency"`
	Notes    string          `json:"notes"`
	Amount   float64         `json:"amount"`
	Lines    []quoteLineBody `json:"lines"`
}

// PortalPutQuote creates or replaces the vendor's own quote until the due
// date (409 after; 403 when not invited).
func (a *API) PortalPutQuote(c *gin.Context) {
	vendorID, ok := a.portalVendor(c)
	if !ok {
		return
	}
	var body portalQuoteBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.SubmitVendorQuote(c.Request.Context(), vendorID, strings.TrimSpace(c.Param("id")), repo.QuoteInput{
		Currency: body.Currency, Notes: body.Notes, Amount: body.Amount, Lines: quoteLineInputs(body.Lines),
	}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusOK, gin.H{"data": row})
}

// patchRfqQuote corrects a buyer-entered quote (same body as a new quote;
// vendorId may be omitted and cannot change).
func (a *API) patchRfqQuote(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postRfqQuoteBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.UpdateRfqQuote(c.Request.Context(), strings.TrimSpace(c.Param("id")), strings.TrimSpace(c.Param("quoteId")), repo.QuoteInput{
		VendorID: body.VendorID, Currency: body.Currency, Notes: body.Notes, Amount: body.Amount, Lines: quoteLineInputs(body.Lines),
	}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}

// deleteRfqQuote withdraws a buyer-entered quote. Optional ?reason= goes to
// the audit trail.
func (a *API) deleteRfqQuote(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	err := a.procurement.WithdrawRfqQuote(c.Request.Context(), strings.TrimSpace(c.Param("id")), strings.TrimSpace(c.Param("quoteId")),
		c.Query("reason"), authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.Status(http.StatusNoContent)
}
