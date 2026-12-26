package handlers

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/alvor-technologies/iag-platform-go/objectstore"

	"iag-procurement/backend/internal/middleware"
)

// Attachments for procurement records (supplier invoices, delivery notes, GRN
// evidence) live in the shared public.attachments table, keyed by owner_ref -
// the record's own reference, e.g. an invoice_no like BILL-0584.
//
// Bytes never pass through this service. Upload returns a presigned PUT URL and
// the browser sends the file straight to the bucket; download returns a
// presigned GET. That keeps large files off the request path and means an
// upload does not occupy a service goroutine for its duration.
//
// The metadata row is written BEFORE the object exists, with storage_key set.
// The alternative - write the row after a successful upload - needs the client
// to make a second call it may never make, which loses the file silently. A row
// whose object is missing is visible and fixable; an object nobody recorded is
// not.

const attachmentURLExpiry = 15 * time.Minute

type attachmentCreateRequest struct {
	OwnerType string `json:"ownerType"`
	OwnerRef  string `json:"ownerRef"`
	Filename  string `json:"filename"`
	Mime      string `json:"mime"`
	SizeBytes int64  `json:"sizeBytes"`
}

type attachmentResponse struct {
	ID         string `json:"id"`
	OwnerType  string `json:"ownerType"`
	OwnerRef   string `json:"ownerRef"`
	Filename   string `json:"filename"`
	Mime       string `json:"mime"`
	SizeBytes  int64  `json:"sizeBytes"`
	UploadedBy string `json:"uploadedBy,omitempty"`
	CreatedAt  string `json:"createdAt"`
	UploadURL  string `json:"uploadUrl,omitempty"`
	Pending    bool   `json:"pending"`
	// CanRemove tells this caller whether removing the file would be allowed
	// by who they are and the record's status. The remove call has the last word.
	CanRemove bool `json:"canRemove"`
	// Set only for removed files, which a list shows only with includeRemoved.
	Removed      bool   `json:"removed,omitempty"`
	RemovedAt    string `json:"removedAt,omitempty"`
	RemovedBy    string `json:"removedBy,omitempty"`
	RemoveReason string `json:"removeReason,omitempty"`
}

// postAttachment records an attachment and returns a presigned PUT URL.
func (a *API) postAttachment(c *gin.Context) {
	if a.files == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
			"code":    "STORAGE_UNCONFIGURED",
			"message": "object storage is not configured; set S3_ENDPOINT, S3_BUCKET, S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY",
		}})
		return
	}
	var req attachmentCreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "INVALID_BODY", "message": err.Error()}})
		return
	}
	req.OwnerRef = strings.TrimSpace(req.OwnerRef)
	req.Filename = strings.TrimSpace(req.Filename)
	if req.OwnerRef == "" || req.Filename == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{
			"code": "INVALID_BODY", "message": "ownerRef and filename are required"}})
		return
	}
	if req.OwnerType == "" {
		req.OwnerType = "invoice"
	}
	if !a.canWriteAttachments(c, req.OwnerType, req.OwnerRef) {
		// Same answer whether or not the record exists, so ids can't be probed.
		c.JSON(http.StatusForbidden, gin.H{"error": gin.H{
			"code": "FORBIDDEN", "message": "you may not add files to this record"}})
		return
	}
	a.createAttachment(c, req)
}

// createAttachment writes the row and answers with the presigned PUT. The
// caller has bound and checked req.
func (a *API) createAttachment(c *gin.Context, req attachmentCreateRequest) {
	if req.Mime == "" {
		req.Mime = "application/octet-stream"
	}

	id := uuid.NewString()
	// Namespaced by service and owner so keys stay readable in the bucket and
	// two services cannot collide on one.
	key := fmt.Sprintf("procurement/%s/%s/%s", req.OwnerType, req.OwnerRef, id)

	_, err := a.pool.Exec(c.Request.Context(), `
		INSERT INTO public.attachments
		    (id, owner_service, owner_type, owner_ref, filename, mime, size_bytes,
		     storage_key, uploaded_by, uploaded_at, created_at)
		VALUES ($1, 'procurement', $2, $3, $4, $5, $6, $7, $8, now(), now())`,
		id, req.OwnerType, req.OwnerRef, req.Filename, req.Mime, req.SizeBytes,
		key, principalEmail(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": err.Error()}})
		return
	}

	c.JSON(http.StatusCreated, attachmentResponse{
		ID: id, OwnerType: req.OwnerType, OwnerRef: req.OwnerRef,
		Filename: req.Filename, Mime: req.Mime, SizeBytes: req.SizeBytes,
		UploadedBy: principalEmail(c), CreatedAt: time.Now().UTC().Format(time.RFC3339),
		UploadURL: a.files.PresignPut(key, attachmentURLExpiry),
		Pending:   true, CanRemove: true,
	})
}

// listAttachments returns the attachments recorded against one owner reference.
func (a *API) listAttachments(c *gin.Context) {
	ref := strings.TrimSpace(c.Query("ownerRef"))
	if ref == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{
			"code": "INVALID_QUERY", "message": "ownerRef is required"}})
		return
	}
	// ownerType is optional and narrows the result. Two record kinds can carry
	// the same reference - a purchase order and the invoice raised against it
	// are both addressed by an id the caller chose - so a client that knows
	// which kind it is asking about should be able to say so rather than
	// filtering the other kind out on the far side.
	ownerType := strings.TrimSpace(c.Query("ownerType"))
	if !a.canReadAttachments(c, ownerType, ref) {
		attachmentNotFound(c)
		return
	}
	a.writeAttachmentList(c, ref, ownerType, true)
}

// writeAttachmentList answers with the attachments of one owner reference.
// Removed files are left out unless staff is set and ?includeRemoved=true. The
// supplier portal passes staff=false: it never sees removed files and is never
// offered Remove.
func (a *API) writeAttachmentList(c *gin.Context, ref, ownerType string, staff bool) {
	includeRemoved := staff && c.Query("includeRemoved") == "true"
	rows, err := a.pool.Query(c.Request.Context(), `
		SELECT a.id::text, a.owner_type, a.owner_ref, a.filename, a.mime, a.size_bytes,
		       coalesce(a.uploaded_by,''), a.created_at, a.storage_key IS NULL,
		       r.attachment_id IS NOT NULL, r.removed_at,
		       coalesce(r.removed_by_email,''), coalesce(r.remove_reason,'')
		  FROM public.attachments a
		  LEFT JOIN attachment_removals r ON r.attachment_id = a.id::text
		 WHERE a.owner_service = 'procurement' AND a.owner_ref = $1
		   AND ($2 = '' OR a.owner_type = $2)
		   AND ($3::boolean OR r.attachment_id IS NULL)
		 ORDER BY a.created_at DESC`, ref, ownerType, includeRemoved)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": err.Error()}})
		return
	}
	defer rows.Close()

	out := []attachmentResponse{}
	for rows.Next() {
		var r attachmentResponse
		var created time.Time
		var removedAt *time.Time
		// pending here means "no storage_key recorded" - the migrated rows are
		// in that state until the backfill uploads their bytes.
		if err := rows.Scan(&r.ID, &r.OwnerType, &r.OwnerRef, &r.Filename, &r.Mime,
			&r.SizeBytes, &r.UploadedBy, &created, &r.Pending,
			&r.Removed, &removedAt, &r.RemovedBy, &r.RemoveReason); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": err.Error()}})
			return
		}
		r.CreatedAt = created.UTC().Format(time.RFC3339)
		if removedAt != nil {
			r.RemovedAt = removedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": err.Error()}})
		return
	}
	// canRemove needs a query per record kind, so it is worked out after the
	// rows are closed and once per distinct owner type.
	if staff {
		for i := range out {
			if !out[i].Removed {
				out[i].CanRemove = a.canRemoveAttachment(c, out[i].OwnerType, out[i].OwnerRef, out[i].UploadedBy)
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"attachments": out})
}

// getAttachmentURL returns a short-lived download URL for one attachment.
func (a *API) getAttachmentURL(c *gin.Context) {
	if a.files == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
			"code": "STORAGE_UNCONFIGURED", "message": "object storage is not configured"}})
		return
	}
	a.writeAttachmentURL(c, c.Param("id"), c.Query("includeRemoved") == "true", func(ownerType, ownerRef string) bool {
		return a.canReadAttachments(c, ownerType, ownerRef)
	})
}

// writeAttachmentURL answers with a download URL for one attachment. allow,
// when set, sees the attachment's owner and refuses with a 404 by returning
// false. A removed file is a 404 unless includeRemoved is set (staff only: this
// is how an auditor opens evidence that was taken off a record).
func (a *API) writeAttachmentURL(c *gin.Context, id string, includeRemoved bool, allow func(ownerType, ownerRef string) bool) {
	var key, filename, ownerType, ownerRef string
	err := a.pool.QueryRow(c.Request.Context(), `
		SELECT coalesce(a.storage_key,''), a.filename, a.owner_type, a.owner_ref
		  FROM public.attachments a
		  LEFT JOIN attachment_removals r ON r.attachment_id = a.id::text
		 WHERE a.id::text = $1 AND a.owner_service = 'procurement'
		   AND ($2::boolean OR r.attachment_id IS NULL)`, id, includeRemoved).Scan(&key, &filename, &ownerType, &ownerRef)
	if err != nil || (allow != nil && !allow(ownerType, ownerRef)) {
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"code": "NOT_FOUND", "message": "attachment not found"}})
		return
	}
	if key == "" {
		// Distinguishable on purpose: the record exists but its bytes were never
		// uploaded to the bucket. Saying "not found" here would hide a backlog.
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{
			"code":    "NOT_UPLOADED",
			"message": "this attachment has no object yet; its bytes are still awaiting migration to object storage",
		}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"filename": filename, "url": a.files.PresignGet(key, attachmentURLExpiry)})
}

type attachmentRemoveRequest struct {
	Reason string `json:"reason"`
}

// removeAttachment takes a file off its record: POST /attachments/:id/remove
// with {"reason": "..."}. Nothing is deleted: the public.attachments row and
// the stored object stay, and attachment_removals records who, when and why.
func (a *API) removeAttachment(c *gin.Context) {
	var req attachmentRemoveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "INVALID_BODY", "message": "send a reason for removing the file"}})
		return
	}
	a.doRemoveAttachment(c, req.Reason)
}

// deleteAttachment is the old DELETE /attachments/:id, now the same soft
// removal: the reason comes from the JSON body or ?reason=, and without one the
// answer is 400. It never deletes the row or the stored object. Clients should
// prefer POST /attachments/:id/remove, since some proxies drop a DELETE body.
func (a *API) deleteAttachment(c *gin.Context) {
	reason := c.Query("reason")
	if reason == "" && c.Request.Body != nil {
		var req attachmentRemoveRequest
		// An empty or malformed body just means no reason was sent.
		if err := c.ShouldBindJSON(&req); err == nil {
			reason = req.Reason
		}
	}
	a.doRemoveAttachment(c, reason)
}

func (a *API) doRemoveAttachment(c *gin.Context, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "REASON_REQUIRED", "message": "give a reason for removing the file"}})
		return
	}
	ctx := c.Request.Context()
	id := strings.TrimSpace(c.Param("id"))
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": "could not remove the attachment"}})
		return
	}
	defer tx.Rollback(ctx)

	var ownerType, ownerRef, filename, uploadedBy string
	var removed bool
	err = tx.QueryRow(ctx, `
		SELECT a.owner_type, a.owner_ref, a.filename, coalesce(a.uploaded_by,''),
		       EXISTS (SELECT 1 FROM attachment_removals r WHERE r.attachment_id = a.id::text)
		  FROM public.attachments a
		 WHERE a.id::text = $1 AND a.owner_service = 'procurement'
		   FOR UPDATE OF a`, id).Scan(&ownerType, &ownerRef, &filename, &uploadedBy, &removed)
	// Someone with no business on the record gets the same 404 as a missing id.
	if err != nil || !(a.canWriteAttachments(c, ownerType, ownerRef) || managesAttachments(c, ownerType)) {
		attachmentNotFound(c)
		return
	}
	if removed {
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": "CONFLICT", "message": "this file has already been removed"}})
		return
	}
	switch a.attachmentRemoval(c, ownerType, ownerRef, uploadedBy) {
	case removeNotYours:
		c.JSON(http.StatusForbidden, gin.H{"error": gin.H{"code": "FORBIDDEN",
			"message": "only the person who added this file, or a procurement manager, can remove it"}})
		return
	case removeSettled:
		c.JSON(http.StatusForbidden, gin.H{"error": gin.H{"code": "RECORD_SETTLED",
			"message": "this record is already approved, so only a procurement manager can remove its files"}})
		return
	case removeError:
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": "could not check the record"}})
		return
	}
	by := principalEmail(c)
	if _, err := tx.Exec(ctx, `
		INSERT INTO attachment_removals (attachment_id, removed_by_email, remove_reason)
		VALUES ($1, $2, $3)`, id, by, reason); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": "could not remove the attachment"}})
		return
	}
	actor := by
	if actor == "" {
		actor = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		actor, "attachment-removed", ownerRef,
		fmt.Sprintf("file %q taken off %s %s (attachment %s): %s", filename, ownerType, ownerRef, id, reason)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": "could not record the removal"}})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"code": "DB_ERROR", "message": "could not remove the attachment"}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id, "removed": true, "removedBy": by, "removeReason": reason})
}

// principalEmail returns the authenticated caller's email, or "" when the route
// is reached without one. It is recorded for provenance only, so an empty value
// is not an error.
func principalEmail(c *gin.Context) string {
	if v, ok := c.Get(middleware.CtxEmail); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// presignPutter is the subset of the store these handlers need, so the API
// struct does not depend on the concrete S3 type.
type presignPutter interface {
	PresignPut(key string, expiry time.Duration) string
	PresignGet(key string, expiry time.Duration) string
}

var _ presignPutter = (*objectstore.S3Store)(nil)
