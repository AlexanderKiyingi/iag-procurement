package handlers

import (
	"iag-procurement/backend/internal/hrdept"

	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainhttp"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-procurement/backend/internal/auditlog"
	"iag-procurement/backend/internal/cache"
	"iag-procurement/backend/internal/config"
	"iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/iam"
	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/notifications"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
	"iag-procurement/backend/internal/signals"
)

type API struct {
	pool         *pgxpool.Pool
	seed         *repo.Seed
	procurement  *repo.Procurement
	cache        *cache.Client
	cfg          *config.Config
	notify       *notifications.Service
	bus          *signals.Bus
	iam          *iam.Service
	rbac         *rbac.Store
	audit        *auditlog.Store
	platformAuth *middleware.PlatformAuth
	publisher    *events.Publisher
	files        presignPutter
	departments  *hrdept.Source
}

func NewAPI(d Deps) *API {
	return &API{
		pool:         d.Pool,
		seed:         d.Seed,
		procurement:  d.Procurement,
		cache:        d.Cache,
		cfg:          d.Config,
		notify:       d.Notify,
		bus:          d.Bus,
		iam:          d.IAM,
		rbac:         d.RBAC,
		audit:        d.Audit,
		platformAuth: d.PlatformAuth,
		publisher:    d.Publisher,
		departments:  d.HRDepartments,
		// A typed nil would make the interface non-nil and defeat the guard
		// in the handlers, so leave it unset when storage is unconfigured.
		files: func() presignPutter {
			if d.Files == nil {
				return nil
			}
			return d.Files
		}(),
	}
}

func (a *API) Mount(r *gin.Engine) {
	r.Use(middleware.SecurityHeaders())
	r.Use(middleware.CORS(a.cfg.CORSAllowOrigin))
	r.GET("/health", a.health)
	r.GET("/healthz", a.health)
	r.GET("/ready", a.ready)

	if a.rbac == nil {
		log.Fatal("api: Deps.RBAC is required (permission checks)")
	}

	legacyAuth := a.cfg.AuthMode == "legacy"
	if legacyAuth && a.iam == nil {
		log.Fatal("api: Deps.IAM is required when AUTH_MODE=legacy")
	}
	if !legacyAuth && a.platformAuth == nil {
		log.Fatal("api: Deps.PlatformAuth is required when AUTH_MODE=gateway or jwt")
	}

	if a.platformAuth != nil {
		r.Use(a.platformAuth.AttachPrincipal())
	}

	v1 := r.Group("/api/v1")
	if a.audit != nil {
		v1.Use(middleware.RequestAudit(a.audit))
	}
	{
		if legacyAuth {
			v1.POST("/auth/login", a.postLogin)
		}

		// A service reads the state of the request it sent here: fleet shows it
		// on a fuel request and waits for it before fuel is given out.
		byOrigin := []gin.HandlerFunc{a.getRequisitionByOrigin}
		if legacyAuth {
			byOrigin = append([]gin.HandlerFunc{middleware.JWTAuth(a.iam), middleware.RequirePermission(rbac.ViewSeed)}, byOrigin...)
		} else {
			byOrigin = append([]gin.HandlerFunc{a.platformAuth.RequireServiceOrPermission(rbac.ViewSeed)}, byOrigin...)
		}
		v1.GET("/requisitions/by-origin", byOrigin...)
		// Fleet approves its own orders and fuel, and asks here whether the
		// person may pass the amount for their department.
		if !legacyAuth {
			v1.POST("/approval-limits/check", a.platformAuth.RequireServiceOrPermission(rbac.ManageApprovalChains), a.checkDepartmentLimit)
		}

		// The CRM shows suppliers and their orders, read with its own service
		// login; people need the same permission as every other list.
		crmRead := []gin.HandlerFunc{middleware.JWTAuth(a.iam), middleware.RequirePermission(rbac.ViewSeed), actingForMiddleware()}
		if !legacyAuth {
			crmRead = []gin.HandlerFunc{a.platformAuth.RequireServiceOrPermission(rbac.ViewSeed, "iag-crm"), actingForMiddleware()}
		}
		v1.Group("", crmRead...).GET("/vendors", a.listVendors)
		// Whoever records goods receipts must see the order being received.
		orderRead := []gin.HandlerFunc{middleware.JWTAuth(a.iam), middleware.RequireAnyPermission(rbac.ViewSeed, rbac.AddGrn), actingForMiddleware()}
		if !legacyAuth {
			orderRead = []gin.HandlerFunc{a.platformAuth.RequireServiceOrAnyPermission([]string{rbac.ViewSeed, rbac.AddGrn}, "iag-crm"), actingForMiddleware()}
		}
		v1.Group("", orderRead...).
			GET("/purchase-orders", a.listPOs).
			GET("/purchase-orders/:id", a.getPurchaseOrder)

		sec := v1.Group("")
		if legacyAuth {
			sec.Use(middleware.JWTAuth(a.iam))
		} else {
			sec.Use(a.platformAuth.RequireAuth())
		}
		sec.Use(actingForMiddleware())
		{
			sec.GET("/auth/me", a.getMe)

			// The items an order names, for the same reader as the order.
			sec.GET("/items", middleware.RequireAnyPermission(rbac.ViewSeed, rbac.AddGrn), a.listItems)

			// The app's own settings (request-email contacts, enabled tabs,
			// company details, ...): read by anyone signed in, so a requester
			// sees the same tabs; changed under mut below (migration 073).
			sec.GET("/app-settings", a.listAppSettings)
			sec.GET("/app-settings/:name", a.getAppSetting)

			// Failures the frontend saw (failed saves, writes this deployment
			// has nowhere to put) go to the audit log rather than the screen.
			// Any signed-in caller; the actor comes from the token.
			sec.POST("/audit/client-events", a.postClientEvent)

			// Attachments for procurement records. Bytes never pass through this
			// service: create returns a presigned PUT and download returns a
			// presigned GET, so the browser talks to the bucket directly.
			sec.POST("/attachments", a.postAttachment)
			sec.GET("/attachments", a.listAttachments)
			sec.GET("/attachments/:id/url", a.getAttachmentURL)
			// What the caller may do is decided per record in the handlers
			// (attachment_access.go): the permission depends on the kind of
			// record, which is only known from the body, query or row.
			sec.POST("/attachments/:id/remove", a.removeAttachment)
			// DELETE is the same soft removal and needs a reason, never a hard delete.
			sec.DELETE("/attachments/:id", a.deleteAttachment)

			data := sec.Group("")
			data.Use(middleware.RequirePermission(rbac.ViewSeed))
			{
				data.GET("/seed", a.getSeed)
				// Stock items no finance item has claimed, for a person to
				// resolve (finance owns stock items).
				data.GET("/items/unlinked", a.listUnlinkedItems)
				data.GET("/budgets", a.listBudgets)
				// Finance's control levels and every overspend they let through.
				data.GET("/budgets/controls", a.listBudgetControls)
				data.GET("/budgets/overruns", a.listBudgetOverruns)
				data.GET("/fx-rates", a.listFXRates)
				data.GET("/requisitions", a.listRequisitions)
				data.GET("/requisitions/approval-tiers", a.listApprovalTiers)
				data.GET("/purchase-orders/approval-tiers", a.listPOApprovalTiers)
				data.GET("/admin/approval-tiers/:kind", a.getApprovalTiers)
				data.GET("/admin/fleet-fuel/backfill", a.fleetFuelBackfill)
				// Desk-based approval, alongside the amount-band tiers above.
				data.GET("/requisitions/approval-chains", a.listApprovalChains)
				data.GET("/requisitions/approval-chains/:chain", a.getApprovalChain)
				data.GET("/approval-chains/:chain", a.getApprovalChain)
				if a.procurement == nil || a.procurement.ChainStore() == nil {
					data.GET("/admin/approval-chains", a.listDeskMatrix)
				}
				data.GET("/requisitions/:id/desk", a.getRequisitionDeskProgress)
				// The queue: what is waiting on the caller's own desks.
				data.GET("/approvals/desk", a.approvalDesk)
				// Requisitions and orders waiting on a plain (non-desk)
				// approval that the caller may sign next.
				data.GET("/approvals/direct", a.directApprovals)
				// Switches the screens need, and HR's departments for the
				// department picker (HR owns departments).
				data.GET("/capabilities", a.getCapabilities)
				data.GET("/departments", a.listDepartments)
				data.GET("/rfqs", a.listRfqs)
				data.GET("/rfqs/:id", a.getRfq)
				data.GET("/rfqs/:id/quotes", a.listRfqQuotes)
				data.GET("/rfqs/:id/evaluation", a.getRfqEvaluation)
				data.GET("/rfqs/:id/scoring", a.getRfqScoring)
				data.GET("/purchase-orders/:id/approval", a.getPurchaseOrderApproval)
				data.GET("/orders", a.listPOs)
				data.GET("/grns", a.listGrns)
				data.GET("/invoices", a.listInvoices)
				a.supplierReturnReads(data)
				a.landedCostReads(data)
				a.buyingProcessReads(data)
				data.GET("/delivery-notes", a.listDeliveryNotes)
				data.GET("/contracts", a.listContracts)
				data.GET("/contracts/:id/lines", a.listContractLines)
				data.GET("/payments", a.listPayments)
				data.GET("/audit", a.listAudit)
				// Year summary for the frontend's Reports page.
				data.GET("/reports/summary", a.getReportsSummary)
				data.GET("/reports/spend", a.getSpendReport)
				data.GET("/reports/supplier-scores", a.getSupplierScores)
			}

			// Budget planning (migration 045). The gates admit planners and
			// readers; planScopeOf narrows each call to the caller's departments.
			plans := sec.Group("")
			{
				read := middleware.RequireAnyPermission(rbac.ViewPlans, rbac.ViewSeed)
				write := middleware.RequireAnyPermission(rbac.ChangePlans, rbac.ChangeBudget)
				plans.GET("/plans/budgets", read, a.listPlanBudgets)
				plans.GET("/budgets/:id/plan", read, a.getBudgetPlan)
				plans.PUT("/budgets/:id/plan/quarter-caps", write, a.putQuarterCaps)
				plans.POST("/budgets/:id/plan/:kind", write, a.savePlanEntry)
				plans.PUT("/budgets/:id/plan/:kind/:entryId", write, a.savePlanEntry)
				plans.DELETE("/budgets/:id/plan/:kind/:entryId", write, a.deletePlanEntry)
			}

			// Purchase requests from staff in other departments' apps. Asking
			// only: the requisition lands Pending Approval like any other.
			sec.POST("/requests", middleware.RequirePermission(rbac.RequestPurchase), a.postPurchaseRequest)
			sec.GET("/requests/mine", middleware.RequireAnyPermission(rbac.RequestPurchase, rbac.AddRequisition), a.listMyPurchaseRequests)

			// The department's own approval of those requests. Who may decide is
			// the list of limits, so there is no permission to hold.
			sec.GET("/requests/department", a.listDepartmentRequests)
			sec.POST("/requests/:id/department-approve", a.approveDepartmentRequest)
			sec.POST("/requests/:id/department-decline", a.declineDepartmentRequest)

			// How much each person or role may approve. Procurement and Finance
			// both set it.
			limits := sec.Group("", middleware.RequireAnyPermission(rbac.ManageApprovalChains, rbac.ManageFinanceApprovals))
			limits.GET("/approval-limits", a.listApprovalLimits)
			limits.PUT("/approval-limits", a.putApprovalLimit)
			limits.DELETE("/approval-limits/:id", a.deleteApprovalLimit)

			mut := sec.Group("")
			mut.POST("/requisitions", middleware.RequirePermission(rbac.AddRequisition), a.postRequisition)
			mut.PATCH("/requisitions/:id", middleware.RequirePermission(rbac.ChangeRequisition), a.patchRequisition)
			mut.POST("/requisitions/:id/approve", middleware.RequirePermission(rbac.ChangeRequisition), a.approveRequisition)
			mut.POST("/requisitions/:id/reject", middleware.RequirePermission(rbac.ChangeRequisition), a.rejectRequisition)
			mut.DELETE("/requisitions/:id", middleware.RequirePermission(rbac.DeleteRequisition), a.deleteRequisition)
			// Desk chain. change_requisition gates the route; which desk the
			// caller may actually act on is decided by role inside the engine,
			// so a Clerk with change_requisition still cannot sign for the GM.
			mut.POST("/requisitions/:id/desk/open", middleware.RequirePermission(rbac.ChangeRequisition), a.openRequisitionDeskChain)
			mut.POST("/requisitions/:id/desk/submit", middleware.RequirePermission(rbac.ChangeRequisition), a.submitRequisitionToDesk)
			mut.POST("/requisitions/:id/desk/advance", middleware.RequirePermission(rbac.ChangeRequisition), a.advanceRequisitionDesk)
			mut.POST("/requisitions/:id/desk/reject", middleware.RequirePermission(rbac.ChangeRequisition), a.rejectRequisitionDesk)
			mut.POST("/requisitions/:id/desk/amend", middleware.RequirePermission(rbac.ChangeRequisition), a.amendRequisitionDesk)
			mut.POST("/requisitions/:id/desk/cancel", middleware.RequirePermission(rbac.ChangeRequisition), a.cancelRequisitionDesk)
			mut.POST("/requisitions/:id/desk/reopen", middleware.RequirePermission(rbac.ChangeRequisition), a.reopenRequisitionDesk)
			// The desk matrix itself is configuration, not code: who holds each
			// desk, the order, and the amount bands are edited here and take
			// effect immediately — no redeploy.
			if st := a.chainStore(); st != nil {
				// APPROVAL_CHAINS_FROM_DB: the shared admin API every service
				// serves to the iag-admin Approval chains screen — versions,
				// history, draft then confirm. It replaces the routes below.
				admin := mut.Group("", middleware.RequirePermission(rbac.ManageApprovalChains))
				(&chainhttp.Handlers{
					Store:   st,
					ActorID: authActorEmail,
					MayConfirmMoney: func(c *gin.Context) bool {
						return middleware.HasPerm(c, rbac.ConfirmMoneyApprovalChains)
					},
				}).MountAdmin(admin)
			} else {
				mut.PUT("/admin/approval-chains/:chain", middleware.RequirePermission(rbac.ManageApprovalChains), a.putDeskChain)
				mut.DELETE("/admin/approval-chains/:chain", middleware.RequirePermission(rbac.ManageApprovalChains), a.deleteDeskChain)
				mut.POST("/admin/approval-chains/reload", middleware.RequirePermission(rbac.ManageApprovalChains), a.reloadDeskChains)
			}
			mut.PUT("/admin/approval-tiers/:kind", middleware.RequirePermission(rbac.ManageApprovalChains), a.putApprovalTiers)
			mut.POST("/admin/vendors/republish", middleware.RequirePermission(rbac.ChangeVendor), a.republishVendors)
			mut.PUT("/app-settings/:name", middleware.RequireAnyPermission(rbac.ManageApprovalChains, rbac.ManageSupplierSettings, rbac.ChangeBudget), a.putAppSetting)
			mut.POST("/purchase-orders", middleware.RequirePermission(rbac.AddPurchaseOrder), a.postPurchaseOrder)
			mut.PATCH("/purchase-orders/:id", middleware.RequirePermission(rbac.ChangePurchaseOrder), a.patchPurchaseOrder)
			mut.PUT("/purchase-orders/:id/contract", middleware.RequirePermission(rbac.ChangePurchaseOrder), a.putPOContract)
			mut.POST("/purchase-orders/:id/approve", a.requireAnyPOApprovalPerm(), a.approvePurchaseOrder)
			mut.POST("/purchase-orders/:id/reject", a.requireAnyPOApprovalPerm(), a.rejectPurchaseOrder)
			mut.DELETE("/purchase-orders/:id", middleware.RequirePermission(rbac.DeletePurchaseOrder), a.deletePurchaseOrder)
			mut.POST("/vendors", middleware.RequirePermission(rbac.AddVendor), a.postVendor)
			mut.PATCH("/vendors/:id", middleware.RequirePermission(rbac.ChangeVendor), a.patchVendor)
			mut.PATCH("/vendors/:id/quality-status", middleware.RequirePermission(rbac.ChangeVendor), a.patchVendorQualityStatus)
			mut.DELETE("/vendors/:id", middleware.RequirePermission(rbac.DeleteVendor), a.deleteVendor)
			mut.POST("/items", middleware.RequirePermission(rbac.AddItem), a.postItem)
			mut.PATCH("/items/:id", middleware.RequirePermission(rbac.ChangeItem), a.patchItem)
			mut.PUT("/items/:id/over-receipt", middleware.RequirePermission(rbac.ChangeItem), a.putItemOverReceipt)
			mut.DELETE("/items/:id", middleware.RequirePermission(rbac.DeleteItem), a.deleteItem)
			mut.POST("/budgets", middleware.RequirePermission(rbac.AddBudget), a.postBudget)
			mut.PATCH("/budgets/:id", middleware.RequirePermission(rbac.ChangeBudget), a.patchBudget)
			mut.DELETE("/budgets/:id", middleware.RequirePermission(rbac.DeleteBudget), a.deleteBudget)
			// Rates gate budget conversion, so the budget-change grant owns them (no new code to fail closed).
			mut.POST("/fx-rates", middleware.RequirePermission(rbac.ChangeBudget), a.postFXRate)
			mut.DELETE("/fx-rates/:currency/:asOfDate", middleware.RequirePermission(rbac.ChangeBudget), a.deleteFXRate)
			mut.POST("/rfqs", middleware.RequirePermission(rbac.AddRfq), a.postRfq)
			mut.PATCH("/rfqs/:id", middleware.RequirePermission(rbac.ChangeRfq), a.patchRfq)
			mut.DELETE("/rfqs/:id", middleware.RequirePermission(rbac.DeleteRfq), a.deleteRfq)
			mut.POST("/rfqs/:id/quotes", middleware.RequirePermission(rbac.ChangeRfq), a.postRfqQuote)
			mut.PATCH("/rfqs/:id/quotes/:quoteId", middleware.RequirePermission(rbac.ChangeRfq), a.patchRfqQuote)
			mut.DELETE("/rfqs/:id/quotes/:quoteId", middleware.RequirePermission(rbac.ChangeRfq), a.deleteRfqQuote)
			mut.POST("/rfqs/:id/award", middleware.RequirePermission(rbac.ChangeRfq), a.awardRfq)
			mut.POST("/rfqs/:id/award-split", middleware.RequirePermission(rbac.ChangeRfq), a.awardRfqSplit)
			mut.PUT("/rfqs/:id/scoring", middleware.RequirePermission(rbac.ChangeRfq), a.putRfqScoring)
			mut.PUT("/rfqs/:id/scores", middleware.RequirePermission(rbac.ChangeRfq), a.putRfqScores)
			mut.POST("/grns", middleware.RequirePermission(rbac.AddGrn), a.postGrn)
			mut.PATCH("/grns/:id", middleware.RequirePermission(rbac.ChangeGrn), a.patchGrn)
			mut.DELETE("/grns/:id", middleware.RequirePermission(rbac.DeleteGrn), a.deleteGrn)
			mut.POST("/grns/:id/accept", a.acceptGrnService)
			mut.POST("/grns/:id/reverse", middleware.RequirePermission(rbac.ChangeGrn), a.reverseGrn)
			a.supplierReturnWrites(mut)
			a.landedCostWrites(mut)
			a.buyingProcessWrites(mut)
			mut.POST("/invoices", middleware.RequirePermission(rbac.AddInvoice), a.postInvoice)
			mut.PATCH("/invoices/:id", middleware.RequirePermission(rbac.ChangeInvoice), a.patchInvoice)
			mut.POST("/invoices/:id/approve", middleware.RequirePermission(rbac.ApproveInvoice), a.approveInvoice)
			// A supplier's portal invoice waits for a buyer (migration 047).
			mut.POST("/invoices/:id/accept", middleware.RequirePermission(rbac.ChangeInvoice), a.acceptSupplierInvoice)
			mut.POST("/invoices/:id/reject-submission", middleware.RequirePermission(rbac.ChangeInvoice), a.rejectSupplierInvoice)
			mut.DELETE("/invoices/:id", middleware.RequirePermission(rbac.DeleteInvoice), a.deleteInvoice)
			mut.POST("/contracts", middleware.RequirePermission(rbac.AddContract), a.postContract)
			mut.PATCH("/contracts/:id", middleware.RequirePermission(rbac.ChangeContract), a.patchContract)
			mut.POST("/contracts/:id/lines", middleware.RequirePermission(rbac.ChangeContract), a.postContractLine)
			mut.PATCH("/contracts/:id/lines/:lineId", middleware.RequirePermission(rbac.ChangeContract), a.patchContractLine)
			mut.DELETE("/contracts/:id/lines/:lineId", middleware.RequirePermission(rbac.ChangeContract), a.deleteContractLine)
			mut.PUT("/contracts/:id/cm-link", middleware.RequirePermission(rbac.ChangeContract), a.putContractCMLink)
			mut.DELETE("/contracts/:id", middleware.RequirePermission(rbac.DeleteContract), a.deleteContract)

			a.registerSupplierRoutes(data, mut)

			inbox := sec.Group("")
			inbox.Use(middleware.RequirePermission(rbac.ViewInbox))
			{
				inbox.GET("/notifications", a.listNotifications)
				inbox.PATCH("/notifications/:id/read", a.markNotificationRead)
			}

			emit := sec.Group("")
			emit.Use(middleware.RequirePermission(rbac.EmitNotification))
			emit.POST("/notifications/emit", a.emitNotification)

			portal := sec.Group("/portal")
			portal.GET("/me", middleware.RequirePermission(rbac.ViewOwnPO), a.PortalMe)
			portal.GET("/purchase-orders", middleware.RequirePermission(rbac.ViewOwnPO), a.PortalPOs)
			portal.GET("/invoices", middleware.RequirePermission(rbac.ViewOwnInvoice), a.PortalInvoices)
			portal.GET("/rfqs", middleware.RequirePermission(rbac.ViewOwnRfq), a.PortalRfqs)
			portal.GET("/rfqs/:id", middleware.RequirePermission(rbac.ViewOwnRfq), a.PortalRfq)
			portal.PUT("/rfqs/:id/quote", middleware.RequirePermission(rbac.SubmitOwnQuote), a.PortalPutQuote)
			portal.GET("/purchase-orders/:id/lpo.pdf", middleware.RequirePermission(rbac.ViewOwnPO), a.PortalLPO)
			// Supplier self-service (frontend plan D3, migration 047).
			portal.POST("/purchase-orders/:id/acknowledge", middleware.RequirePermission(rbac.AcknowledgeOwnPO), a.PortalAcknowledgePO)
			portal.POST("/invoices", middleware.RequirePermission(rbac.SubmitOwnInvoice), a.PortalSubmitInvoice)
			portal.POST("/purchase-orders/:id/delivery-notes", middleware.RequirePermission(rbac.SubmitOwnDeliveryNote), a.PortalSubmitDeliveryNote)
			portal.GET("/delivery-notes", middleware.RequirePermission(rbac.ViewOwnPO), a.PortalDeliveryNotes)
			portal.POST("/delivery-notes/:id/withdraw", middleware.RequirePermission(rbac.SubmitOwnDeliveryNote), a.PortalWithdrawDeliveryNote)
			// Attachments on the vendor's own invoices, delivery notes and quotes.
			portal.POST("/attachments", middleware.RequireAnyPermission(rbac.SubmitOwnInvoice, rbac.SubmitOwnDeliveryNote, rbac.SubmitOwnQuote), a.PortalPostAttachment)
			portal.GET("/attachments", middleware.RequireAnyPermission(rbac.ViewOwnPO, rbac.ViewOwnInvoice), a.PortalListAttachments)
			portal.GET("/attachments/:id/url", middleware.RequireAnyPermission(rbac.ViewOwnPO, rbac.ViewOwnInvoice), a.PortalAttachmentURL)

			al := sec.Group("")
			al.Use(middleware.RequirePermission(rbac.ViewAPIAudit))
			al.GET("/admin/audit-logs", a.listAPIAuditLogs)
			// Every setting, for IAG Admin's Procurement page. Same guard as
			// the audit log: this service has no separate admin-read permission.
			al.GET("/admin/settings", gin.WrapF(SettingsRegistry(a.cfg).Handler()))

			bp := sec.Group("")
			bp.Use(middleware.RequirePermission(rbac.ManageBudgetPeriod))
			bp.POST("/admin/budgets/close-period", a.closeBudgetPeriod)
			bp.POST("/admin/budgets/release-draft-reservations", a.releaseDraftReservations)

			if legacyAuth {
				ap := sec.Group("")
				ap.Use(middleware.RequirePermission(rbac.ViewPermission))
				ap.GET("/admin/permissions", a.listAdminPermissions)

				ag := sec.Group("")
				ag.Use(middleware.RequirePermission(rbac.ViewGroup))
				ag.GET("/admin/groups", a.listAdminGroups)

				au := sec.Group("")
				au.Use(middleware.RequirePermission(rbac.ViewUser))
				au.GET("/admin/users", a.listAdminUsers)
				au.POST("/admin/users", middleware.RequirePermission(rbac.ChangeUser), a.postAdminCreateUser)
				au.PATCH("/admin/users/:id/password", middleware.RequirePermission(rbac.ChangeUser), a.patchAdminUserPassword)
				au.PATCH("/admin/users/:id", middleware.RequirePermission(rbac.ChangeUser), a.patchAdminUser)
				au.PUT("/admin/users/:id/groups", middleware.RequirePermission(rbac.ChangeUser), a.putAdminUserGroups)

				agMut := sec.Group("")
				agMut.Use(middleware.RequirePermission(rbac.ViewGroup))
				agMut.Use(middleware.RequirePermission(rbac.ChangeGroup))
				agMut.PUT("/admin/groups/:id/permissions", a.putGroupPermissions)
			} else {
				a.mountDeprecatedAdminIAM(sec)
			}
		}
	}
}

func (a *API) health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok", "service": a.cfg.ServiceName})
}

// mountDeprecatedAdminIAM registers explicit 410 routes for the embedded IAM
// admin API removed in jwt/gateway mode. Gin cannot register a catch-all
// /admin/*path alongside /admin/audit-logs and /admin/budgets/close-period.
func (a *API) mountDeprecatedAdminIAM(sec *gin.RouterGroup) {
	paths := []string{
		"/admin/permissions",
		"/admin/groups",
		"/admin/groups/:id/permissions",
		"/admin/users",
		"/admin/users/:id",
		"/admin/users/:id/password",
	}
	for _, p := range paths {
		sec.GET(p, a.adminIAMDeprecated)
		sec.POST(p, a.adminIAMDeprecated)
		sec.PATCH(p, a.adminIAMDeprecated)
		sec.PUT(p, a.adminIAMDeprecated)
		sec.DELETE(p, a.adminIAMDeprecated)
	}
}

func (a *API) adminIAMDeprecated(c *gin.Context) {
	c.JSON(http.StatusGone, gin.H{
		"error": gin.H{
			"code":    "GONE",
			"message": "Embedded admin IAM removed; use iag-authentication admin API (/api/v1/authentication/v1/admin) for users, groups, and permissions.",
		},
	})
}

func (a *API) ready(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	if a.pool != nil {
		if err := a.pool.Ping(ctx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "postgres": err.Error()})
			return
		}
	}
	if a.cache != nil {
		if err := a.cache.Ping(ctx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "redis": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "service": a.cfg.ServiceName})
}

// InvalidateSeedCache drops the shared seed snapshot in Redis. Call it from
// any mutating handler after a successful DB commit so GET /api/v1/seed and
// slice routes cannot return stale data.
func (a *API) InvalidateSeedCache(ctx context.Context) {
	if err := a.cache.InvalidateSeedPayload(ctx); err != nil {
		log.Printf("redis invalidate seed: %v", err)
	}
}

// loadCached returns the full seed payload, using the same Redis entry as GET /seed
// so list routes stay consistent and avoid hammering Postgres on every slice request.
func (a *API) loadCached(c *gin.Context) (*models.SeedData, bool) {
	var cached models.SeedData
	ok, err := a.cache.GetJSON(c.Request.Context(), cache.KeySeedPayloadV1, &cached)
	if err != nil {
		log.Printf("redis get seed: %v", err)
	}
	if ok {
		return &cached, true
	}

	data, err := a.seed.Load(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return nil, false
	}
	if err := a.cache.SetJSON(c.Request.Context(), cache.KeySeedPayloadV1, data, a.cfg.SeedCacheTTL); err != nil {
		log.Printf("redis set seed: %v", err)
	}
	return data, true
}

func (a *API) getSeed(c *gin.Context) {
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d)
}

func (a *API) listVendors(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListVendors(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Vendors)
}

func (a *API) listItems(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListItems(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Items)
}

// Budgets, RFQs, GRNs, contracts and payments answer from the database whenever
// the caller pages, like every other list route. They previously had no paged
// path at all: the ?limit/&offset an adapter sent was parsed and then ignored,
// and the response always came from the shared Seed.Load() snapshot. That made
// a single unreadable column in one table (items.attrs) fatal to all of them,
// and made every write invisible until the snapshot's TTL lapsed.
//
// The unpaged fallback stays for callers that predate paging.
func (a *API) listBudgets(c *gin.Context) {
	// ?dept=&open=true backs the requisition budget picker.
	dept := strings.TrimSpace(c.Query("dept"))
	open := strings.EqualFold(strings.TrimSpace(c.Query("open")), "true") || strings.TrimSpace(c.Query("open")) == "1"
	if (dept != "" || open) && a.procurement != nil {
		limit, offset, _, _ := parsePage(c)
		if strings.TrimSpace(c.Query("limit")) == "" {
			limit = maxPageLimit
		}
		rows, err := a.procurement.ListBudgetsForDept(c.Request.Context(), dept, open, limit, offset)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListBudgets(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Budgets)
}

func (a *API) listRequisitions(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListRequisitions(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Requisitions)
}

// getRequisitionByOrigin returns the requisition imported for a given source
// system + reference (?system=fleet&ref=FREQ-…), so the originating service can
// reconcile its record against procurement's approval state. 404 when no import
// exists yet.
func (a *API) getRequisitionByOrigin(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "requisition lookup requires the database-backed store"})
		return
	}
	system := c.Query("system")
	ref := c.Query("ref")
	row, err := a.procurement.GetRequisitionByOrigin(c.Request.Context(), system, ref)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, row)
}

func (a *API) listRfqs(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListRfqs(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Rfqs)
}

func (a *API) listPOs(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListPurchaseOrders(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Pos)
}

func (a *API) listGrns(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListGrns(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Grns)
}

func (a *API) listInvoices(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListInvoices(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Invoices)
}

func (a *API) listContracts(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListContracts(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Contracts)
}

func (a *API) listPayments(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListPayments(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Payments)
}

func (a *API) listAudit(c *gin.Context) {
	if limit, offset, q, ok := parsePage(c); ok && a.procurement != nil {
		rows, err := a.procurement.ListAudit(c.Request.Context(), limit, offset, q)
		if mapProcurementErr(c, err) {
			return
		}
		c.JSON(http.StatusOK, rows)
		return
	}
	d, ok := a.loadCached(c)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, d.Audit)
}

func (a *API) listUnlinkedItems(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database not configured"})
		return
	}
	rows, err := a.procurement.ListUnlinkedStockItems(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": rows})
}

// chainStore is procurement's chainstore when APPROVAL_CHAINS_FROM_DB is on.
func (a *API) chainStore() *chainstore.Store {
	if a.procurement == nil {
		return nil
	}
	return a.procurement.ChainStore()
}
