package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/migrate"
	"iag-procurement/backend/internal/rbac"
)

// Soft removal of files (migration 072). Requires TEST_DATABASE_URL.
func TestAttachmentSoftRemoval(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run database tests")
	}
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	pool, err := db.NewPool(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.attachments (
		id UUID PRIMARY KEY, owner_service TEXT NOT NULL, owner_type TEXT NOT NULL, owner_ref TEXT NOT NULL,
		filename TEXT NOT NULL, mime TEXT NOT NULL DEFAULT '', size_bytes BIGINT NOT NULL DEFAULT 0, checksum TEXT,
		storage_key TEXT, source_blob_id UUID, uploaded_by TEXT NOT NULL DEFAULT '', uploaded_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	a := &API{pool: pool, files: &fakeFiles{}}

	type resp struct {
		code int
		body string
	}
	call := func(email string, perms []string, method, path, body string) resp {
		w := httptest.NewRecorder()
		_, r := gin.CreateTestContext(w)
		r.Use(func(c *gin.Context) {
			c.Set(middleware.CtxEmail, email)
			c.Set(middleware.CtxPerms, perms)
		})
		r.POST("/attachments", a.postAttachment)
		r.GET("/attachments", a.listAttachments)
		r.GET("/attachments/:id/url", a.getAttachmentURL)
		r.POST("/attachments/:id/remove", a.removeAttachment)
		r.DELETE("/attachments/:id", a.deleteAttachment)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return resp{w.Code, w.Body.String()}
	}
	list := func(email string, perms []string, ref, extra string) []map[string]any {
		t.Helper()
		r := call(email, perms, "GET", "/attachments?ownerRef="+ref+extra, "")
		if r.code != 200 {
			t.Fatalf("list: %d %s", r.code, r.body)
		}
		var out struct{ Attachments []map[string]any }
		if err := json.Unmarshal([]byte(r.body), &out); err != nil {
			t.Fatal(err)
		}
		return out.Attachments
	}

	uploader := "up-" + uuid.NewString() + "@x"
	clerk := []string{rbac.ViewSeed, rbac.AddInvoice, rbac.ChangeInvoice}
	manager := []string{rbac.ViewSeed, rbac.ChangeInvoice, rbac.DeleteInvoice}
	other := []string{rbac.ViewSeed, rbac.ChangeInvoice}

	vendor := ""
	if err := pool.QueryRow(ctx, `INSERT INTO vendors (name) VALUES ('V') RETURNING id::text`).Scan(&vendor); err != nil {
		t.Fatal(err)
	}
	mkInvoice := func(status string) (id, no string) {
		no = "BILL-" + uuid.NewString()
		if err := pool.QueryRow(ctx, `INSERT INTO invoices (invoice_no, vendor_id, status) VALUES ($1,$2,$3) RETURNING id::text`, no, vendor, status).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Uploads go through the real create route so uploaded_by is recorded.
	upload := func(ref string) string {
		r := call(uploader, clerk, "POST", "/attachments", `{"ownerType":"invoice","ownerRef":"`+ref+`","filename":"a.pdf"}`)
		if r.code != 201 {
			t.Fatalf("upload: %d %s", r.code, r.body)
		}
		var o struct{ ID string }
		_ = json.Unmarshal([]byte(r.body), &o)
		// The object is "uploaded": give it a key so the URL route can serve it.
		return o.ID
	}
	count := func(q string, args ...any) (n int) {
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	reason := `{"reason":"wrong invoice"}`

	// Draft document: the uploader can remove their own file; the row stays.
	_, draftNo := mkInvoice("Draft")
	f1 := upload(draftNo)
	if got := list(uploader, clerk, draftNo, ""); len(got) != 1 || got[0]["canRemove"] != true || got[0]["uploadedBy"] != uploader {
		t.Fatalf("list before removal: %v", got)
	}
	// Another user (even with write rights) cannot, and sees no Remove.
	if got := list("else@x", other, draftNo, ""); got[0]["canRemove"] != false {
		t.Errorf("other user canRemove = %v", got[0]["canRemove"])
	}
	if r := call("else@x", other, "POST", "/attachments/"+f1+"/remove", reason); r.code != 403 {
		t.Errorf("another user removes: %d %s", r.code, r.body)
	}
	// Reason required on both routes.
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/attachments/" + f1 + "/remove", `{}`},
		{"POST", "/attachments/" + f1 + "/remove", `{"reason":"   "}`},
		{"POST", "/attachments/" + f1 + "/remove", ``},
		{"DELETE", "/attachments/" + f1, ``},
		{"DELETE", "/attachments/" + f1, `{"reason":""}`},
		{"DELETE", "/attachments/" + f1 + "?reason=%20", ``},
	} {
		if r := call(uploader, clerk, c.method, c.path, c.body); r.code != 400 {
			t.Errorf("%s %s %q: %d, want 400", c.method, c.path, c.body, r.code)
		}
	}
	if count(`SELECT count(*) FROM attachment_removals WHERE attachment_id = $1`, f1) != 0 {
		t.Fatal("a refused removal left a record")
	}
	// The URL works while the file is on the record.
	if _, err := pool.Exec(ctx, `UPDATE public.attachments SET storage_key = 'k1' WHERE id = $1`, f1); err != nil {
		t.Fatal(err)
	}
	if r := call(uploader, clerk, "GET", "/attachments/"+f1+"/url", ""); r.code != 200 {
		t.Fatalf("url before removal: %d", r.code)
	}
	if r := call(uploader, clerk, "POST", "/attachments/"+f1+"/remove", reason); r.code != 200 {
		t.Fatalf("uploader removes own draft file: %d %s", r.code, r.body)
	}
	if r := call(uploader, clerk, "POST", "/attachments/"+f1+"/remove", reason); r.code != 409 {
		t.Errorf("removing twice: %d", r.code)
	}
	// Audit record and the shared row both survive.
	if count(`SELECT count(*) FROM audit_entries WHERE action = 'attachment-removed' AND target = $1 AND username = $2 AND detail LIKE '%wrong invoice%'`, draftNo, uploader) != 1 {
		t.Error("no audit entry for the removal")
	}
	if count(`SELECT count(*) FROM public.attachments WHERE id = $1 AND storage_key = 'k1'`, f1) != 1 {
		t.Error("the attachment row was changed or deleted")
	}
	// Hidden from the list; shown with includeRemoved, with who/when/why.
	if got := list(uploader, clerk, draftNo, ""); len(got) != 0 {
		t.Errorf("removed file still listed: %v", got)
	}
	got := list(uploader, clerk, draftNo, "&includeRemoved=true")
	if len(got) != 1 || got[0]["removed"] != true || got[0]["removedBy"] != uploader ||
		got[0]["removeReason"] != "wrong invoice" || got[0]["removedAt"] == nil || got[0]["canRemove"] != false {
		t.Errorf("includeRemoved: %v", got)
	}
	// The URL is a 404 for a removed file unless includeRemoved is given.
	if r := call(uploader, clerk, "GET", "/attachments/"+f1+"/url", ""); r.code != 404 {
		t.Errorf("url of removed file: %d", r.code)
	}
	if r := call(uploader, clerk, "GET", "/attachments/"+f1+"/url?includeRemoved=true", ""); r.code != 200 {
		t.Errorf("url of removed file for audit: %d", r.code)
	}

	// DELETE is a soft removal too: with a reason (query or body) the file goes
	// off the record, and nothing is ever deleted.
	before := count(`SELECT count(*) FROM public.attachments WHERE owner_service='procurement'`)
	f2, f3 := upload(draftNo), upload(draftNo)
	for _, c := range []struct{ id, path, body string }{
		{f2, "/attachments/" + f2 + "?reason=duplicate", ""},
		{f3, "/attachments/" + f3, `{"reason":"duplicate"}`},
	} {
		if r := call(uploader, clerk, "DELETE", c.path, c.body); r.code != 200 {
			t.Errorf("DELETE %s: %d %s", c.path, r.code, r.body)
		}
	}
	if after := count(`SELECT count(*) FROM public.attachments WHERE owner_service='procurement'`); after != before+2 {
		t.Errorf("DELETE removed rows: %d -> %d", before+2, after)
	}
	if count(`SELECT count(*) FROM attachment_removals WHERE attachment_id IN ($1,$2)`, f2, f3) != 2 {
		t.Error("DELETE did not record the removals")
	}

	// Approved invoice: the uploader may not; the manager (delete_invoice) may.
	_, apprNo := mkInvoice("Approved")
	f4 := upload(apprNo)
	if got := list(uploader, clerk, apprNo, ""); got[0]["canRemove"] != false {
		t.Errorf("uploader canRemove on approved: %v", got[0]["canRemove"])
	}
	if r := call(uploader, clerk, "POST", "/attachments/"+f4+"/remove", reason); r.code != 403 || !strings.Contains(r.body, "RECORD_SETTLED") {
		t.Errorf("uploader on approved invoice: %d %s", r.code, r.body)
	}
	if got := list("boss@x", manager, apprNo, ""); got[0]["canRemove"] != true {
		t.Errorf("manager canRemove on approved: %v", got[0]["canRemove"])
	}
	if r := call("boss@x", manager, "POST", "/attachments/"+f4+"/remove", `{}`); r.code != 400 {
		t.Errorf("manager without reason: %d", r.code)
	}
	if r := call("boss@x", manager, "POST", "/attachments/"+f4+"/remove", reason); r.code != 200 {
		t.Errorf("manager on approved invoice: %d %s", r.code, r.body)
	}

	// GRN: posted needs delete_grn; a pending one belongs to its uploader.
	grnPerms := []string{rbac.ViewSeed, rbac.AddGrn, rbac.ChangeGrn}
	up := func(kind, ref string) string {
		r := call(uploader, grnPerms, "POST", "/attachments", `{"ownerType":"`+kind+`","ownerRef":"`+ref+`","filename":"g.pdf"}`)
		var o struct{ ID string }
		_ = json.Unmarshal([]byte(r.body), &o)
		return o.ID
	}
	var grnPending, grnPosted string
	for _, g := range []struct {
		dst    *string
		status string
	}{{&grnPending, "Pending"}, {&grnPosted, "Posted"}} {
		doc := "GRN-" + uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO grns (doc_no, status, vendor_id) VALUES ($1,$2,$3)`, doc, g.status, vendor); err != nil {
			t.Fatal(err)
		}
		*g.dst = up("grn", doc)
	}
	if r := call(uploader, grnPerms, "POST", "/attachments/"+grnPosted+"/remove", reason); r.code != 403 {
		t.Errorf("uploader on posted GRN: %d", r.code)
	}
	if r := call("boss@x", []string{rbac.ViewSeed, rbac.DeleteGrn}, "POST", "/attachments/"+grnPosted+"/remove", reason); r.code != 200 {
		t.Errorf("manager on posted GRN: %d %s", r.code, r.body)
	}
	if r := call(uploader, grnPerms, "POST", "/attachments/"+grnPending+"/remove", reason); r.code != http.StatusOK {
		t.Errorf("uploader on pending GRN: %d %s", r.code, r.body)
	}
}
