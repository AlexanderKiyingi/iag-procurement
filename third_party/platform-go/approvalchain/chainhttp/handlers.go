// Package chainhttp serves a service's stored approval chains over HTTP: a read
// API apps use to draw trackers and buttons, and an admin API the iag-admin
// "Approval chains" screen uses to change them.
//
// The service mounts each half on a route group carrying its own permission
// check (read: any signed-in user; admin: <service>.manage_approval_chains).
// The handlers do not check permissions themselves.
package chainhttp

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

// Handlers serves one store.
type Handlers struct {
	Store *chainstore.Store
	// ActorID names the signed-in person (their email). Required for changes.
	ActorID func(*gin.Context) string
	// MayConfirmMoney reports whether the caller may confirm a change to a
	// chain that moves money. Nil lets anyone who reached the admin routes
	// confirm; the store still refuses the person who drafted the change.
	MayConfirmMoney func(*gin.Context) bool
}

// MountRead registers GET /approval-chains and GET /approval-chains/:chain.
func (h *Handlers) MountRead(g gin.IRoutes) {
	g.GET("/approval-chains", h.listActive)
	g.GET("/approval-chains/:chain", h.getActive)
}

// MountAdmin registers the admin routes under /admin/approval-chains.
func (h *Handlers) MountAdmin(g gin.IRoutes) {
	g.GET("/admin/approval-chains", h.adminList)
	g.GET("/admin/approval-chains/:chain/history", h.history)
	g.PUT("/admin/approval-chains/:chain", h.draft)
	g.POST("/admin/approval-chains/:chain/confirm", h.confirm)
	g.DELETE("/admin/approval-chains/:chain/draft", h.discard)
	g.POST("/admin/approval-chains/reload", h.reload)
}

func (h *Handlers) listActive(c *gin.Context) {
	items, err := h.Store.Active(c.Request.Context())
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"service": h.Store.Service(), "items": items})
}

// getActive returns the active version, or with ?version=N that version, so a
// request pinned to an old version can still draw its own tracker.
func (h *Handlers) getActive(c *gin.Context) {
	key, v := chainstore.SplitKey(c.Param("chain"))
	if q := strings.TrimSpace(c.Query("version")); q != "" {
		_, v = chainstore.SplitKey("x@" + q)
	}
	var (
		def chainstore.Definition
		err error
	)
	if v > 0 {
		def, err = h.Store.Version(c.Request.Context(), key, v)
		if err == nil && (def.Status == chainstore.StatusDraft || def.Status == chainstore.StatusDiscarded) {
			err = chainstore.ErrUnknownChain // drafts are for the admin screen only
		}
	} else {
		def, err = h.Store.ActiveOne(c.Request.Context(), key)
	}
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(http.StatusOK, def)
}

func (h *Handlers) adminList(c *gin.Context) {
	items, err := h.Store.Chains(c.Request.Context())
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"service": h.Store.Service(), "items": items, "warnings": h.Store.Warnings()})
}

func (h *Handlers) history(c *gin.Context) {
	items, err := h.Store.History(c.Request.Context(), c.Param("chain"), 200)
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

type draftBody struct {
	chainstore.Definition
	Note string `json:"note"`
}

func (h *Handlers) draft(c *gin.Context) {
	var body draftBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "The chain could not be read: " + err.Error()})
		return
	}
	def, err := h.Store.Draft(c.Request.Context(), c.Param("chain"), body.Definition, h.actor(c), body.Note)
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(http.StatusOK, def)
}

type noteBody struct {
	Note string `json:"note"`
}

func (h *Handlers) confirm(c *gin.Context) {
	var body noteBody
	_ = c.ShouldBindJSON(&body)
	may := true
	if h.MayConfirmMoney != nil {
		may = h.MayConfirmMoney(c)
	}
	def, err := h.Store.Confirm(c.Request.Context(), c.Param("chain"), h.actor(c), body.Note, may)
	if err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(http.StatusOK, def)
}

func (h *Handlers) discard(c *gin.Context) {
	var body noteBody
	_ = c.ShouldBindJSON(&body)
	if err := h.Store.Discard(c.Request.Context(), c.Param("chain"), h.actor(c), body.Note); err != nil {
		writeErr(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *Handlers) reload(c *gin.Context) {
	if _, err := h.Store.Reload(c.Request.Context()); err != nil {
		writeErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"reloaded": true, "warnings": h.Store.Warnings()})
}

func (h *Handlers) actor(c *gin.Context) string {
	if h.ActorID == nil {
		return ""
	}
	return strings.TrimSpace(h.ActorID(c))
}

// writeErr maps store errors to status codes with a message a person can act on.
func writeErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, chainstore.ErrUnknownChain):
		c.JSON(http.StatusNotFound, gin.H{"error": "There is no such approval chain."})
	case errors.Is(err, chainstore.ErrInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": strings.TrimPrefix(err.Error(), "chainstore: ")})
	case errors.Is(err, chainstore.ErrNoDraft):
		c.JSON(http.StatusConflict, gin.H{"error": "This chain has no change waiting to be confirmed."})
	case errors.Is(err, chainstore.ErrSameConfirmer):
		c.JSON(http.StatusConflict, gin.H{"error": "This chain moves money, so someone other than the person who made the change must confirm it."})
	case errors.Is(err, chainstore.ErrMayNotConfirm):
		c.JSON(http.StatusForbidden, gin.H{"error": "You may not confirm changes to a chain that moves money."})
	case errors.Is(err, chainstore.ErrBlankActor):
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Sign in again to change approval chains."})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "The approval chains could not be read or saved."})
		_ = c.Error(err)
	}
}
