package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
)

// Who may touch an attachment follows the record it hangs off. Signing in is
// not enough: suppliers and other portal accounts sign in too, and they have
// /portal/attachments, which checks that the record is theirs.

// attachmentOwner is one kind of record attachments hang off.
type attachmentOwner struct {
	table string
	// refs are the columns a stored owner_ref may hold: the id, or the human
	// reference older rows were filed under (an invoice_no like BILL-0584).
	refs []string
	// write are the permissions that let staff add or remove its files.
	write []string
	// manage lets its holder remove files even once the record is settled:
	// the permission that deletes that kind of record.
	manage string
	// settled are the (lower-case) statuses whose files are evidence of a
	// decision and can no longer be removed.
	settled []string
}

var attachmentOwners = map[string]attachmentOwner{
	"requisition": {"requisitions", []string{"id::text", "doc_no"},
		[]string{rbac.AddRequisition, rbac.ChangeRequisition}, rbac.DeleteRequisition, []string{"approved", "ordered", "fulfilled", "closed"}},
	"purchase-order": {"purchase_orders", []string{"id::text", "doc_no"},
		[]string{rbac.AddPurchaseOrder, rbac.ChangePurchaseOrder}, rbac.DeletePurchaseOrder, []string{"approved", "ordered", "partially received", "received", "closed"}},
	"vendor": {"vendors", []string{"id::text", "code"},
		[]string{rbac.AddVendor, rbac.ChangeVendor}, rbac.DeleteVendor, nil},
	"rfq": {"rfqs", []string{"id::text", "doc_no"},
		[]string{rbac.AddRfq, rbac.ChangeRfq}, rbac.DeleteRfq, []string{"awarded"}},
	"quote": {"rfq_quotes", []string{"id::text", "doc_no"},
		[]string{rbac.ChangeRfq}, rbac.DeleteRfq, nil},
	"grn": {"grns", []string{"id::text", "doc_no"},
		[]string{rbac.AddGrn, rbac.ChangeGrn}, rbac.DeleteGrn, []string{"posted", "received"}},
	"delivery_note": {"delivery_notes", []string{"id::text"},
		[]string{rbac.AddGrn, rbac.ChangeGrn}, rbac.DeleteGrn, []string{"received"}},
	"invoice": {"invoices", []string{"id::text", "invoice_no"},
		[]string{rbac.AddInvoice, rbac.ChangeInvoice}, rbac.DeleteInvoice, []string{"approved", "paid", "part paid", "partially paid"}},
	"contract": {"contracts", []string{"id::text", "doc_no"},
		[]string{rbac.AddContract, rbac.ChangeContract}, rbac.DeleteContract, nil},
}

// attachmentOwnerKind maps the spellings in use onto the keys above.
func attachmentOwnerKind(ownerType string) string {
	k := strings.ToLower(strings.TrimSpace(ownerType))
	switch k {
	case "purchase_order", "po":
		return "purchase-order"
	case "delivery-note":
		return "delivery_note"
	case "supplier":
		return "vendor"
	}
	return k
}

func hasAnyPerm(c *gin.Context, codes []string) bool {
	for _, code := range codes {
		if middleware.HasPerm(c, code) {
			return true
		}
	}
	return false
}

// canReadAttachments: staff who may read procurement records, or the person
// who asked for the requisition the files are on.
func (a *API) canReadAttachments(c *gin.Context, ownerType, ownerRef string) bool {
	return middleware.HasPerm(c, rbac.ViewSeed) || a.ownsRequisition(c, ownerType, ownerRef)
}

// canWriteAttachments: staff who may change that kind of record, or the
// requester on their own requisition. A kind this service does not know (old
// rows, "document") needs the right to change procurement records at all.
func (a *API) canWriteAttachments(c *gin.Context, ownerType, ownerRef string) bool {
	if o, ok := attachmentOwners[attachmentOwnerKind(ownerType)]; ok {
		return hasAnyPerm(c, o.write) || a.ownsRequisition(c, ownerType, ownerRef)
	}
	return hasAnyPerm(c, []string{rbac.ChangeRequisition, rbac.ChangePurchaseOrder, rbac.ChangeInvoice})
}

// ownsRequisition reports whether the caller asked for this requisition. It
// also needs the right to ask, so a supplier account whose address happens to
// be on a requisition does not pass.
func (a *API) ownsRequisition(c *gin.Context, ownerType, ownerRef string) bool {
	email := authActorEmail(c)
	if attachmentOwnerKind(ownerType) != "requisition" || email == "" || a.pool == nil ||
		!hasAnyPerm(c, []string{rbac.RequestPurchase, rbac.AddRequisition}) {
		return false
	}
	var ok bool
	err := a.pool.QueryRow(c.Request.Context(), `
		SELECT EXISTS (SELECT 1 FROM requisitions
		                WHERE (id::text = $1 OR doc_no = $1) AND lower(btrim(requester)) = lower($2))`,
		strings.TrimSpace(ownerRef), email).Scan(&ok)
	return err == nil && ok
}

type removalVerdict int

const (
	removeOK removalVerdict = iota
	removeNotYours
	removeSettled
	removeError
)

// attachmentRemoval decides whether the caller may take this file off its
// record. The caller has already passed canWriteAttachments.
//
//   - A holder of the kind's delete permission (the manager) may always, even
//     once the record is settled.
//   - Anyone else may only if they uploaded the file (uploaded_by is the
//     uploader's email; files recorded without one belong to managers only)
//     and the record is not yet settled (approved, posted, received or paid).
func (a *API) attachmentRemoval(c *gin.Context, ownerType, ownerRef, uploadedBy string) removalVerdict {
	if managesAttachments(c, ownerType) {
		return removeOK
	}
	me := authActorEmail(c)
	if me == "" || uploadedBy == "" || !strings.EqualFold(me, strings.TrimSpace(uploadedBy)) {
		return removeNotYours
	}
	settled, err := a.attachmentSettled(c, ownerType, ownerRef)
	if err != nil {
		return removeError
	}
	if settled {
		return removeSettled
	}
	return removeOK
}

// managesAttachments: the caller holds the permission that deletes this kind
// of record (delete_invoice for an invoice, delete_grn for a GRN, ...).
func managesAttachments(c *gin.Context, ownerType string) bool {
	o, ok := attachmentOwners[attachmentOwnerKind(ownerType)]
	return ok && o.manage != "" && middleware.HasPerm(c, o.manage)
}

// canRemoveAttachment is attachmentRemoval as a yes/no, for the list.
func (a *API) canRemoveAttachment(c *gin.Context, ownerType, ownerRef, uploadedBy string) bool {
	return (a.canWriteAttachments(c, ownerType, ownerRef) || managesAttachments(c, ownerType)) &&
		a.attachmentRemoval(c, ownerType, ownerRef, uploadedBy) == removeOK
}

// attachmentSettled reports whether the record is approved, posted or paid.
func (a *API) attachmentSettled(c *gin.Context, ownerType, ownerRef string) (bool, error) {
	o, ok := attachmentOwners[attachmentOwnerKind(ownerType)]
	if !ok || len(o.settled) == 0 {
		return false, nil
	}
	var settled bool
	err := a.pool.QueryRow(c.Request.Context(), `
		SELECT EXISTS (SELECT 1 FROM `+o.table+`
		                WHERE (`+strings.Join(o.refs, " = $1 OR ")+` = $1) AND lower(btrim(status)) = ANY($2))`,
		strings.TrimSpace(ownerRef), o.settled).Scan(&settled)
	return settled, err
}

func attachmentNotFound(c *gin.Context) {
	c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"code": "NOT_FOUND", "message": "attachment not found"}})
}
