package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// registerSupplierRoutes adds the supplier compliance, document and rule
// endpoints (plan phase 4). Staff only: nothing here is on the supplier portal,
// so a supplier cannot read or change anyone's tax number or documents.
func (a *API) registerSupplierRoutes(data, mut *gin.RouterGroup) {
	data.GET("/vendors/duplicates", a.vendorDuplicates)
	data.GET("/vendors/:id/compliance", a.getVendorCompliance)
	data.GET("/vendors/:id/documents", a.listVendorDocuments)
	data.GET("/admin/supplier-document-requirements", a.listDocRequirements)
	data.GET("/admin/supplier-settings", a.listSupplierSettings)
	data.GET("/purchase-orders/:id/supplier-messages", a.supplierMessagesFor("purchase_order"))
	data.GET("/purchase-orders/:id/lpo", a.getLPOStatus)
	data.GET("/purchase-orders/:id/lpo.pdf", a.getLPO)
	mut.POST("/purchase-orders/:id/lpo/email", middleware.RequirePermission(rbac.ChangePurchaseOrder), a.emailLPO)
	data.GET("/rfqs/:id/supplier-messages", a.supplierMessagesFor("rfq"))
	data.GET("/invoices/:id/supplier-messages", a.supplierMessagesFor("invoice"))

	mut.PUT("/vendors/:id/compliance", middleware.RequirePermission(rbac.ChangeVendor), a.putVendorCompliance)
	mut.POST("/vendors/:id/documents", middleware.RequirePermission(rbac.ChangeVendor), a.postVendorDocument)
	mut.PATCH("/vendors/:id/documents/:docId", middleware.RequirePermission(rbac.ChangeVendor), a.patchVendorDocument)
	mut.POST("/vendors/:id/documents/:docId/check", middleware.RequirePermission(rbac.ChangeVendor), a.checkVendorDocument)
	mut.DELETE("/vendors/:id/documents/:docId", middleware.RequirePermission(rbac.ChangeVendor), a.deleteVendorDocument)
	mut.PUT("/admin/supplier-document-requirements", middleware.RequirePermission(rbac.ManageSupplierSettings), a.putDocRequirements)
	// Resend checks the right to change the kind of record the message is about.
	mut.POST("/supplier-messages/:id/resend", a.resendSupplierMessage)
	mut.PUT("/admin/supplier-settings", middleware.RequirePermission(rbac.ManageSupplierSettings), a.putSupplierSettings)

	// Stand-ins and waiting approvals (plan 4.4). Naming a stand-in lends no
	// permission; the signing code checks it, so any signed-in person may use these.
	data.GET("/approvals/stand-ins", a.listStandIns)
	data.GET("/approvals/waiting", a.listWaitingApprovals)
	data.GET("/approvals/reminders", a.listApprovalReminders)
	mut.POST("/approvals/stand-ins", a.postStandIn)
	mut.POST("/approvals/stand-ins/:id/revoke", a.revokeStandIn)
}

func (a *API) procurementReady(c *gin.Context) bool {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "procurement writes not configured"})
		return false
	}
	return true
}

// GET /vendors/duplicates?tin=&name= -> {matches: [{id, code, name, match: "tin"|"name"}]}
func (a *API) vendorDuplicates(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	m, err := a.procurement.FindVendorDuplicates(c.Request.Context(), c.Query("tin"), c.Query("name"))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"matches": m})
}

func (a *API) getVendorCompliance(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	out, err := a.procurement.GetVendorCompliance(c.Request.Context(), c.Param("id"))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, out)
}

type putVendorComplianceBody struct {
	LegalName         *string `json:"legalName"`
	TIN               *string `json:"tin"`
	VATRegistered     *bool   `json:"vatRegistered"`
	WithholdingExempt *bool   `json:"withholdingExempt"`
}

// PUT /vendors/:id/compliance {legalName?, tin?, vatRegistered?, withholdingExempt?}
// Fields left out are unchanged. withholdingExempt is set in Finance: a
// different value is refused with 409. Answers with the compliance view.
func (a *API) putVendorCompliance(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var body putVendorComplianceBody
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	out, err := a.procurement.SetVendorTax(c.Request.Context(), c.Param("id"), repo.VendorTaxChange{
		LegalName: body.LegalName, TIN: body.TIN, VATRegistered: body.VATRegistered, WithholdingExempt: body.WithholdingExempt,
	}, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, out)
}

func (a *API) listVendorDocuments(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	d, err := a.procurement.ListSupplierDocuments(c.Request.Context(), c.Param("id"))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"documents": d})
}

// POST /vendors/:id/documents {docType, number?, issuedOn?, expiresOn?, fileRef?}
func (a *API) postVendorDocument(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var in repo.SupplierDocInput
	if err := bindJSONCoerced(c, &in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	d, err := a.procurement.AddSupplierDocument(c.Request.Context(), c.Param("id"), in, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusCreated, d)
}

func (a *API) patchVendorDocument(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var in repo.SupplierDocInput
	if err := bindJSONCoerced(c, &in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	d, err := a.procurement.UpdateSupplierDocument(c.Request.Context(), c.Param("id"), c.Param("docId"), in, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, d)
}

func (a *API) checkVendorDocument(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	d, err := a.procurement.CheckSupplierDocument(c.Request.Context(), c.Param("id"), c.Param("docId"), authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, d)
}

func (a *API) deleteVendorDocument(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	if mapProcurementErr(c, a.procurement.DeleteSupplierDocument(c.Request.Context(), c.Param("id"), c.Param("docId"), authActorEmail(c))) {
		return
	}
	c.Status(http.StatusNoContent)
}

func (a *API) listDocRequirements(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	r, err := a.procurement.ListDocRequirements(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"requirements": r})
}

// PUT /admin/supplier-document-requirements {requirements: [{category, docType}]}
// replaces the whole list; a blank category means every supplier.
func (a *API) putDocRequirements(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var body struct {
		Requirements []repo.DocRequirement `json:"requirements"`
	}
	if err := bindJSONCoerced(c, &body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	r, err := a.procurement.ReplaceDocRequirements(c.Request.Context(), body.Requirements, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"requirements": r})
}

func (a *API) listSupplierSettings(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	s, err := a.procurement.ListSupplierSettings(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"settings": s})
}

// PUT /admin/supplier-settings {settings: {"compliance_mode": "block", ...}}
func (a *API) putSupplierSettings(c *gin.Context) {
	if !a.procurementReady(c) {
		return
	}
	var body struct {
		Settings map[string]string `json:"settings"`
	}
	if err := bindJSONCoerced(c, &body); err != nil || len(body.Settings) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "send {\"settings\": {\"name\": \"value\"}}"})
		return
	}
	for k := range body.Settings {
		if strings.TrimSpace(k) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "a setting name is blank"})
			return
		}
	}
	s, err := a.procurement.PutSupplierSettings(c.Request.Context(), body.Settings, authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"settings": s})
}
