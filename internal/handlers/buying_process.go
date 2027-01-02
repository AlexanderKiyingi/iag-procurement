package handlers

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// The buying process steps and petty cash (migration 082). No new permissions:
// Finance's steps need the budget permission, the committee's need the RFQ one,
// and a decision needs the approval band its amount falls in.

func (a *API) buyingProcessReads(g *gin.RouterGroup) {
	g.GET("/buying-process", a.withProcurement, a.getBuyingProcess)
	g.GET("/petty-cash", a.withProcurement, a.listPettyCash)
}

func (a *API) buyingProcessWrites(g *gin.RouterGroup) {
	need := middleware.RequirePermission
	g.POST("/requisitions/:id/cash-check", need(rbac.ChangeBudget), a.withProcurement, a.postCashCheck)
	g.PUT("/rfqs/:id/method", need(rbac.ChangeRfq), a.withProcurement, a.putRfqMethod)
	g.POST("/rfqs/:id/opening", need(rbac.ChangeRfq), a.withProcurement, a.postRfqOpening)
	g.POST("/rfqs/:id/recommendation", need(rbac.ChangeRfq), a.withProcurement, a.postRecommendation)
	g.POST("/rfqs/:id/recommendation/decide", a.requireAnyPOApprovalPerm(), a.decideRecommendation)
	g.POST("/purchase-orders/:id/close-file", need(rbac.ChangePurchaseOrder), a.withProcurement, a.postCloseFile)
	g.POST("/petty-cash", need(rbac.AddRequisition), a.withProcurement, a.postPettyCash)
	g.POST("/petty-cash/:id/approve", need(rbac.ChangeRequisition), a.withProcurement, a.decidePettyCash(true))
	g.POST("/petty-cash/:id/reject", need(rbac.ChangeRequisition), a.withProcurement, a.decidePettyCash(false))
	g.POST("/petty-cash/:id/pay", need(rbac.ChangeBudget), a.withProcurement, a.payPettyCash)
}

func (a *API) withProcurement(c *gin.Context) {
	if a.procurement == nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "procurement not configured"})
	}
}

// bindStep reads the body; an empty one is allowed.
func bindStep(c *gin.Context, into any) bool {
	if c.Request.ContentLength == 0 {
		return true
	}
	if err := bindJSONCoerced(c, into); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the request could not be read"})
		return false
	}
	return true
}

func stepID(c *gin.Context) string { return strings.TrimSpace(c.Param("id")) }

func stepDone(c *gin.Context, err error) {
	if !mapProcurementErr(c, err) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

func callerHolds(c *gin.Context) func(string) bool {
	return func(code string) bool { return middleware.HasPerm(c, code) }
}

func (a *API) getBuyingProcess(c *gin.Context) {
	out, err := a.procurement.GetBuyingProcess(c.Request.Context())
	if !mapProcurementErr(c, err) {
		c.JSON(http.StatusOK, out)
	}
}

func (a *API) postCashCheck(c *gin.Context) {
	var b struct {
		Result string `json:"result"`
		PayBy  string `json:"payBy"`
		Note   string `json:"note"`
	}
	if !bindStep(c, &b) {
		return
	}
	payBy, err := parseOptionalDay("2006-01-02", b.PayBy)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "payBy must be YYYY-MM-DD"})
		return
	}
	stepDone(c, a.procurement.SaveCashCheck(c.Request.Context(), stepID(c), b.Result, payBy, b.Note, authActorEmail(c)))
}

func (a *API) putRfqMethod(c *gin.Context) {
	var b struct {
		Method string `json:"method"`
	}
	if bindStep(c, &b) {
		stepDone(c, a.procurement.SetRfqMethod(c.Request.Context(), stepID(c), b.Method, authActorEmail(c)))
	}
}

func (a *API) postRfqOpening(c *gin.Context) {
	var b struct {
		Members []string `json:"members"`
		Note    string   `json:"note"`
	}
	if bindStep(c, &b) {
		stepDone(c, a.procurement.RecordRfqOpening(c.Request.Context(), stepID(c), b.Members, b.Note, authActorEmail(c)))
	}
}

func (a *API) postRecommendation(c *gin.Context) {
	var b struct {
		QuoteIDs []string `json:"quoteIds"`
		Reason   string   `json:"reason"`
	}
	if bindStep(c, &b) {
		stepDone(c, a.procurement.RecommendAward(c.Request.Context(), stepID(c), b.QuoteIDs, b.Reason, authActorEmail(c)))
	}
}

func (a *API) decideRecommendation(c *gin.Context) {
	var b struct {
		Approve *bool  `json:"approve"`
		Note    string `json:"note"`
	}
	if !bindStep(c, &b) {
		return
	}
	if b.Approve == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "approve is required"})
		return
	}
	stepDone(c, a.procurement.DecideAward(c.Request.Context(), stepID(c), *b.Approve, b.Note, authActorEmail(c), callerHolds(c)))
}

func (a *API) postCloseFile(c *gin.Context) {
	var b struct {
		StatementAgrees bool   `json:"statementAgrees"`
		Note            string `json:"note"`
	}
	if bindStep(c, &b) {
		stepDone(c, a.procurement.CloseOrderFile(c.Request.Context(), stepID(c), b.StatementAgrees, b.Note, authActorEmail(c)))
	}
}

func (a *API) listPettyCash(c *gin.Context) {
	out, err := a.procurement.ListPettyCash(c.Request.Context())
	if !mapProcurementErr(c, err) {
		c.JSON(http.StatusOK, out)
	}
}

func voucherDone(c *gin.Context, status int, v *repo.PettyCashVoucher, err error) {
	if !mapProcurementErr(c, err) {
		c.JSON(status, v)
	}
}

func (a *API) postPettyCash(c *gin.Context) {
	var b struct {
		Dept     string  `json:"dept"`
		Supplier string  `json:"supplier"`
		Purpose  string  `json:"purpose"`
		Amount   float64 `json:"amount"`
		SpentOn  string  `json:"spentOn"`
	}
	if !bindStep(c, &b) {
		return
	}
	spent, err := time.Parse("2006-01-02", strings.TrimSpace(b.SpentOn))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "spentOn must be YYYY-MM-DD"})
		return
	}
	dept, ok := a.checkDepartment(c, b.Dept)
	if !ok {
		return
	}
	v, err := a.procurement.CreatePettyCash(c.Request.Context(),
		repo.PettyCashInput{Dept: dept, Supplier: b.Supplier, Purpose: b.Purpose, Amount: b.Amount, SpentOn: spent}, authActorEmail(c))
	voucherDone(c, http.StatusCreated, v, err)
}

func (a *API) decidePettyCash(approve bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var b struct {
			Note string `json:"note"`
		}
		if bindStep(c, &b) {
			v, err := a.procurement.DecidePettyCash(c.Request.Context(), stepID(c), approve, b.Note, authActorEmail(c), callerHolds(c))
			voucherDone(c, http.StatusOK, v, err)
		}
	}
}

func (a *API) payPettyCash(c *gin.Context) {
	var b struct {
		ReceiptNo string `json:"receiptNo"`
	}
	if bindStep(c, &b) {
		v, err := a.procurement.PayPettyCash(c.Request.Context(), stepID(c), b.ReceiptNo, authActorEmail(c))
		voucherDone(c, http.StatusOK, v, err)
	}
}
