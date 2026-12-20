package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/repo"
)

type awardSplitBody struct {
	Justification string `json:"justification"`
	BudgetID      string `json:"budgetId"`
	ExpectedDate  string `json:"expectedDate"`
	// Lines is the winner of each RFQ line: a quote, or a supplier (whose
	// latest quote is meant).
	Lines []struct {
		RfqLineID string `json:"rfqLineId"`
		QuoteID   string `json:"quoteId"`
		VendorID  string `json:"vendorId"`
	} `json:"lines"`
	ContractID             string `json:"contractId"`
	ContractOverrideReason string `json:"contractOverrideReason"`
	poPaymentTermsFields
}

// awardRfqSplit awards each line of an RFQ to the supplier chosen for it and
// returns the orders raised, one per supplier.
func (a *API) awardRfqSplit(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body awardSplitBody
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
	in := repo.SplitAwardInput{
		Justification: body.Justification,
		BudgetID:      strings.TrimSpace(body.BudgetID),
		ExpectedDate:  ex,
		Terms:         body.poPaymentTermsFields.toRepo(),
	}
	for _, l := range body.Lines {
		in.Assignments = append(in.Assignments, repo.SplitAssignment{RfqLineID: l.RfqLineID, QuoteID: l.QuoteID, VendorID: l.VendorID})
	}
	res, err := a.procurement.AwardRfqSplit(ctx, strings.TrimSpace(c.Param("id")), in, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	c.JSON(http.StatusCreated, res)
}

func (a *API) getRfqScoring(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement not configured"})
		return
	}
	row, err := a.procurement.GetRfqScoring(c.Request.Context(), strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}

type scoringBody struct {
	// Weights null clears the scoring.
	Weights *repo.ScoreWeights `json:"weights"`
}

func (a *API) putRfqScoring(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body scoringBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	row, err := a.procurement.SetRfqScoring(c.Request.Context(), strings.TrimSpace(c.Param("id")), body.Weights, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}

type scoresBody struct {
	Scores []struct {
		QuoteID   string   `json:"quoteId"`
		Delivery  *float64 `json:"delivery"`
		Quality   *float64 `json:"quality"`
		Technical *float64 `json:"technical"`
	} `json:"scores"`
}

func (a *API) putRfqScores(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body scoresBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	in := make([]repo.ScoreInput, 0, len(body.Scores))
	for _, s := range body.Scores {
		in = append(in, repo.ScoreInput{QuoteID: s.QuoteID, Delivery: s.Delivery, Quality: s.Quality, Technical: s.Technical})
	}
	row, err := a.procurement.SetRfqScores(c.Request.Context(), strings.TrimSpace(c.Param("id")), in, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}
