package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/repo"
)

// getCapabilities tells the screens which switches are on, so they can hide
// what the service would refuse rather than fail on save.
func (a *API) getCapabilities(c *gin.Context) {
	invoices, depts, budgets, landed := false, false, false, false
	if a.cfg != nil {
		invoices = a.cfg.InvoicesInFinance
		landed = a.cfg.LandedCosts
		budgets = a.cfg.BudgetsFromFinance
		depts = a.cfg.DepartmentsFromHR && a.departments.Configured()
	}
	c.JSON(http.StatusOK, gin.H{
		// POST /invoices answers 409: supplier bills are entered in Finance.
		"invoicesInFinance": invoices,
		// Landed costs can be recorded and posted.
		"landedCosts": landed,
		// Budget and requisition departments must be one of HR's.
		"departmentsFromHR": depts,
		// POST and DELETE /budgets answer 409: budgets are made in Finance.
		"budgetsFromFinance": budgets,
		// What an overspend does where Finance set no control level.
		"budgetDefaultControl": repo.DefaultBudgetLevel(),
	})
}

// listDepartments serves HR's active departments for the department picker.
// configured is false when UPSTREAM_ERP is unset; stale is true when HR could
// not be reached and an earlier list (or none) is served.
func (a *API) listDepartments(c *gin.Context) {
	if !a.departments.Configured() {
		c.JSON(http.StatusOK, gin.H{"items": []any{}, "configured": false, "stale": false})
		return
	}
	items, stale, err := a.departments.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"items": []any{}, "configured": true, "stale": true})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "configured": true, "stale": stale})
}

// checkDepartment returns the department to store for raw: HR's spelling when
// raw is one of HR's departments. With PROCUREMENT_DEPARTMENTS_FROM_HR on, a
// name HR does not know is refused with 422 and ok is false. A blank
// department is left to the existing rules, and when HR's list cannot be read
// at all the name is accepted as typed (a short HR outage must not stop
// purchasing; the stale list is used whenever there is one).
func (a *API) checkDepartment(c *gin.Context, raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || !a.departments.Configured() {
		return raw, true
	}
	name, known, checked := a.departments.Resolve(c.Request.Context(), raw)
	if known {
		return name, true
	}
	if checked && a.cfg != nil && a.cfg.DepartmentsFromHR {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error": "Department \"" + raw + "\" is not in HR's list. Pick the department from HR's list.",
			"code":  "department_not_in_hr",
		})
		return "", false
	}
	return raw, true
}

// directApprovals lists the requisitions and purchase orders the caller may
// approve next outside the desk chains.
func (a *API) directApprovals(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return
	}
	hasPerm := func(code string) bool { return middleware.HasPerm(c, code) }
	items, err := a.procurement.DirectApprovalQueue(c.Request.Context(), authActorEmail(c), hasPerm)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "count": len(items)})
}
