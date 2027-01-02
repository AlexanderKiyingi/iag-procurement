package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// actingForMiddleware reads "I am signing for Y" (?onBehalfOf=Y or the header
// X-On-Behalf-Of) and puts it on the request context. It grants nothing: the
// signing code checks there is a stand-in record for today.
func actingForMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = c.Request.WithContext(repo.WithSigner(c.Request.Context(), callerSigner(c)))
		y := strings.TrimSpace(c.Query("onBehalfOf"))
		if y == "" {
			y = strings.TrimSpace(c.GetHeader("X-On-Behalf-Of"))
		}
		if y != "" {
			c.Request = c.Request.WithContext(repo.WithActingFor(c.Request.Context(), authActorEmail(c), y))
		}
		c.Next()
	}
}

// POST /approvals/stand-ins {standIn, forUser?, from, to, note?} -> the record.
// forUser defaults to the caller; naming someone else needs ManageApprovalChains.
func (a *API) postStandIn(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var in struct {
		StandIn string `json:"standIn"`
		ForUser string `json:"forUser"`
		From    string `json:"from"`
		To      string `json:"to"`
		Note    string `json:"note"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "send standIn, from and to"})
		return
	}
	me := authActorEmail(c)
	if strings.TrimSpace(in.ForUser) == "" {
		in.ForUser = me
	}
	if !strings.EqualFold(strings.TrimSpace(in.ForUser), me) && !middleware.HasPerm(c, rbac.ManageApprovalChains) {
		c.JSON(http.StatusForbidden, gin.H{"error": "you can only name a stand-in for yourself"})
		return
	}
	s, err := a.procurement.CreateStandIn(c.Request.Context(), in.StandIn, in.ForUser, in.From, in.To, in.Note, me)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusCreated, s)
}

// GET /approvals/stand-ins?active=1 -> {items:[…]}.
func (a *API) listStandIns(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	out, err := a.procurement.ListStandIns(c.Request.Context(), c.Query("active") == "1")
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// POST /approvals/stand-ins/:id/revoke ends a record. The covered person or
// an approval-chain administrator may.
func (a *API) revokeStandIn(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	owner, err := a.procurement.StandInOwner(c.Request.Context(), c.Param("id"))
	if mapProcurementErr(c, err) {
		return
	}
	me := authActorEmail(c)
	if !strings.EqualFold(owner, me) && !middleware.HasPerm(c, rbac.ManageApprovalChains) {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the person covered, or an approvals administrator, can end this"})
		return
	}
	s, err := a.procurement.RevokeStandIn(c.Request.Context(), c.Param("id"), me)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, s)
}

// GET /approvals/waiting?mine=1 -> {items:[{kind,id,ref,title,amount,currency,
// step,requiredPerm,waitingSince,waitingWorkingDays,nextLevel,nextLevelPerm}]}.
// mine=1 keeps those whose waiting step needs a permission the caller holds.
func (a *API) listWaitingApprovals(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var mine func(string) bool
	if c.Query("mine") == "1" {
		mine = func(p string) bool { return middleware.HasPerm(c, p) }
	}
	out, err := a.procurement.ListWaitingApprovals(c.Request.Context(), mine)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

// GET /approvals/reminders -> {items:[{id,kind,ref,level,audiencePerm,title,body,createdAt}]}
// for the permissions the caller holds.
func (a *API) listApprovalReminders(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	out, err := a.procurement.ListReminders(c.Request.Context(), func(p string) bool { return middleware.HasPerm(c, p) }, 50)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}
