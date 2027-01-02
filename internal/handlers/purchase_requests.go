package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/repo"
)

// Purchase requests from staff using another department's app (procurement
// inbound requests plan, phase 2). A request lands as a "Pending Approval"
// requisition whose origin is the app it came from; the approval chain decides
// it like any other. The requester is the signed-in caller, never the body.

type postPurchaseRequestBody struct {
	Title          string                      `json:"title"`
	Department     string                      `json:"department"`
	App            string                      `json:"app"`
	RequestID      string                      `json:"requestId"`
	NeededBy       string                      `json:"neededBy"`
	Priority       string                      `json:"priority"`
	Currency       string                      `json:"currency"`
	EstimatedTotal float64                     `json:"estimatedTotal"`
	Justification  string                      `json:"justification"`
	Lines          []repo.RequisitionLineInput `json:"lines"`
}

var requestAppName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,80}$`)

// reservedRequestOrigins are origins services write; a person's request may
// not pose as one of them.
var reservedRequestOrigins = map[string]bool{
	repo.OriginWarehouse: true, "maintenance": true, "fleet": true,
	"project-management": true, "contract-management": true, "pm": true,
}

// requestOrigin names the app a request came from: the body's app, else the
// X-IAG-App header every frontend sends, else "staff".
func requestOrigin(c *gin.Context, app string) string {
	for _, v := range []string{app, c.GetHeader("X-IAG-App")} {
		v = strings.ToLower(strings.TrimSpace(v))
		v = strings.TrimPrefix(v, "iag-")
		if requestAppName.MatchString(v) && !reservedRequestOrigins[v] {
			return v
		}
	}
	return "staff"
}

func normalizeRequestPriority(p string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "", "medium", "normal":
		return "Medium", true
	case "low":
		return "Low", true
	case "high", "urgent", "critical":
		return "High", true
	}
	return "", false
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (a *API) postPurchaseRequest(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	var body postPurchaseRequestBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	requester := authActorEmail(c)
	if requester == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in to send a purchase request"})
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "say what you need (title)"})
		return
	}
	if len(title) > 200 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "keep the title under 200 characters"})
		return
	}
	dept := strings.TrimSpace(body.Department)
	if dept == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "say which department needs it (department)"})
		return
	}
	priority, ok := normalizeRequestPriority(body.Priority)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "priority must be Low, Medium or High"})
		return
	}
	if body.EstimatedTotal < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the estimated total cannot be negative"})
		return
	}
	neededBy, err := parseOptionalDay("2006-01-02", body.NeededBy)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "neededBy must be YYYY-MM-DD"})
		return
	}
	reqID := strings.TrimSpace(body.RequestID)
	if reqID == "" {
		reqID = newRequestID()
	} else if !requestIDPattern.MatchString(reqID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "requestId may hold letters, digits and . _ : - only (80 at most)"})
		return
	}
	origin := requestOrigin(c, body.App)
	// The ref is namespaced by requester, so one person's retry is a no-op and
	// nobody can collide with someone else's request.
	ref := "req:" + strings.ToLower(requester) + ":" + reqID

	budgetID, err := a.procurement.ResolveBudgetForDept(c.Request.Context(), dept)
	if errors.Is(err, repo.ErrNoBudget) {
		budgetID, err = "", nil // kept; procurement sets a budget before approval
	}
	if mapProcurementErr(c, err) {
		return
	}

	signer := callerSigner(c)
	row, err := a.procurement.CreateInboundRequest(c.Request.Context(), repo.InboundRequest{
		OriginSystem:  origin,
		OriginRef:     ref,
		Title:         title,
		Dept:          dept,
		Requester:     requester,
		Priority:      priority,
		Total:         body.EstimatedTotal,
		Currency:      body.Currency,
		BudgetID:      budgetID,
		Justification: strings.TrimSpace(body.Justification),
		NeededBy:      neededBy,
		Lines:         body.Lines,
		AskedBy:       &signer,
	})
	if errors.Is(err, repo.ErrProcurementRequestExists) {
		existing, gerr := a.procurement.GetRequisitionByOrigin(c.Request.Context(), origin, ref)
		if mapProcurementErr(c, gerr) {
			return
		}
		c.JSON(http.StatusOK, existing) // a retry of the same request
		return
	}
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	if row.Status == repo.StatusAwaitingDepartment {
		a.tellDepartmentAsync(c, row)
	}
	c.JSON(http.StatusCreated, row)
}

// listMyPurchaseRequests lists the requisitions the caller asked for, newest
// first, whichever app they came from.
func (a *API) listMyPurchaseRequests(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	requester := authActorEmail(c)
	if requester == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in to see your purchase requests"})
		return
	}
	rows, err := a.procurement.ListRequisitionsByRequester(c.Request.Context(), requester, 200)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": rows})
}
