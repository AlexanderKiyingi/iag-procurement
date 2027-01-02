package handlers

import (
	"context"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/notifications"
	"iag-procurement/backend/internal/repo"
)

// callerSigner is who the caller is for the approval limits: the email and
// roles on their own sign-in.
func callerSigner(c *gin.Context) repo.Signer {
	s := repo.Signer{Email: authActorEmail(c)}
	if claims, ok := middleware.PlatformClaims(c); ok && claims != nil {
		s.Roles = append(append(s.Roles, claims.Roles...), claims.Groups...)
		s.Super = claims.IsSuperuser
	}
	return s
}

// listApprovalLimits: GET /approval-limits.
func (a *API) listApprovalLimits(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	items, err := a.procurement.ListApprovalLimits(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	departments, err := a.procurement.DepartmentsInUse(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "currency": repo.BaseCurrency(), "departments": departments})
}

// putApprovalLimit: PUT /approval-limits {level, department?, holderKind,
// holder, holderName?, maxAmount?}. No maxAmount means any amount.
func (a *API) putApprovalLimit(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var in repo.ApprovalLimit
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Write the limit in numbers."})
		return
	}
	out, err := a.procurement.SaveApprovalLimit(c.Request.Context(), in, callerSigner(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, out)
}

// deleteApprovalLimit: DELETE /approval-limits/:id.
func (a *API) deleteApprovalLimit(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	if mapProcurementErr(c, a.procurement.DeleteApprovalLimit(c.Request.Context(), c.Param("id"), callerSigner(c))) {
		return
	}
	c.Status(http.StatusNoContent)
}

// checkDepartmentLimit: POST /approval-limits/check {department, email, roles,
// amount} -> {allowed, reason}. amount is in the base currency.
func (a *API) checkDepartmentLimit(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var in struct {
		Department string   `json:"department"`
		Email      string   `json:"email"`
		Roles      []string `json:"roles"`
		Amount     float64  `json:"amount"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Department) == "" || in.Amount < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "send department, email, roles and amount"})
		return
	}
	reason, err := a.procurement.DepartmentLimitVerdict(c.Request.Context(), in.Department, repo.Signer{Email: in.Email, Roles: in.Roles}, in.Amount)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"allowed": reason == "", "reason": reason})
}

// listDepartmentRequests: GET /requests/department, what waits for the caller's
// approval on behalf of their department.
func (a *API) listDepartmentRequests(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	items, err := a.procurement.ListDepartmentRequests(c.Request.Context(), callerSigner(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (a *API) approveDepartmentRequest(c *gin.Context) { a.decideDepartmentRequest(c, true) }
func (a *API) declineDepartmentRequest(c *gin.Context) { a.decideDepartmentRequest(c, false) }

func (a *API) decideDepartmentRequest(c *gin.Context, approve bool) {
	if !a.procurementReady(c) {
		return
	}
	var body approvalBody
	if !bindOptionalNote(c, &body) {
		return
	}
	row, err := a.procurement.DecideDepartmentRequest(c.Request.Context(), c.Param("id"), approve, body.Note, callerSigner(c))
	if mapProcurementErr(c, err) {
		return
	}
	a.InvalidateSeedCache(c.Request.Context())
	if !approve {
		a.emitRequisitionStatusChange(c, row, "rejected")
	}
	c.JSON(http.StatusOK, row)
}

// tellDepartmentAsync emails the people named for the department that a request
// waits for them. Best effort, after the response: the request is saved.
func (a *API) tellDepartmentAsync(c *gin.Context, row *models.Requisition) {
	if a.notify == nil {
		return
	}
	ctx := context.WithoutCancel(c.Request.Context())
	go func() {
		ctx, cancel := context.WithTimeout(ctx, deskNotifyTimeout)
		defer cancel()
		to, err := a.procurement.DepartmentApprovers(ctx, row.Dept)
		if err == nil && len(to) > 0 {
			err = a.notify.EnqueueAlertEmail(ctx, notifications.AlertJobPayload{
				To:      to,
				Title:   "A purchase request waits for your approval",
				Message: row.DocNo + ", " + row.Title + ", asked for by " + row.Requester + ".",
				Detail:  "Open Purchase requests in your department's app to approve or decline it.",
			})
		}
		if err != nil {
			log.Printf("department notice for %s: %v", row.DocNo, err)
		}
	}()
}
