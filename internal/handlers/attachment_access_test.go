package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"iag-procurement/backend/internal/db"
	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/migrate"
	"iag-procurement/backend/internal/rbac"
)

type fakeFiles struct{ deleted []string }

func (f *fakeFiles) PresignPut(key string, _ time.Duration) string { return "put:" + key }
func (f *fakeFiles) PresignGet(key string, _ time.Duration) string { return "get:" + key }
func (f *fakeFiles) Delete(key string) error                       { f.deleted = append(f.deleted, key); return nil }

// Every attachment route, for staff, the requester, and accounts with no
// business there. Requires TEST_DATABASE_URL.
func TestAttachmentAccessFollowsTheRecord(t *testing.T) {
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
	// Owned by contract-management's migration 022 in production.
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.attachments (
		id UUID PRIMARY KEY, owner_service TEXT NOT NULL, owner_type TEXT NOT NULL, owner_ref TEXT NOT NULL,
		filename TEXT NOT NULL, mime TEXT NOT NULL DEFAULT '', size_bytes BIGINT NOT NULL DEFAULT 0, checksum TEXT,
		storage_key TEXT, source_blob_id UUID, uploaded_by TEXT NOT NULL DEFAULT '', uploaded_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	files := &fakeFiles{}
	a := &API{pool: pool, files: files}

	call := func(email string, perms []string, method, path, body string) int {
		w := httptest.NewRecorder()
		_, r := gin.CreateTestContext(w)
		r.Use(func(c *gin.Context) {
			c.Set(middleware.CtxEmail, email)
			c.Set(middleware.CtxPerms, perms)
		})
		r.POST("/attachments", a.postAttachment)
		r.GET("/attachments", a.listAttachments)
		r.GET("/attachments/:id/url", a.getAttachmentURL)
		r.DELETE("/attachments/:id", a.deleteAttachment)
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code
	}
	insert := func(sql string, args ...any) (id string) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql+` RETURNING id::text`, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return
	}
	attach := func(ownerType, ownerRef string) string {
		return insert(`INSERT INTO public.attachments (id, owner_service, owner_type, owner_ref, filename, storage_key)
			VALUES ($1, 'procurement', $2, $3, 'f.pdf', 'k')`, uuid.NewString(), ownerType, ownerRef)
	}

	supplier := []string{rbac.ViewOwnPO, rbac.ViewOwnInvoice, rbac.ViewOwnRfq, rbac.SubmitOwnInvoice}
	employee := []string{rbac.RequestPurchase}
	viewer := []string{rbac.ViewSeed}
	apClerk := []string{rbac.ViewSeed, rbac.ChangeInvoice}

	asker := "asker-" + uuid.NewString() + "@x"
	vendor := insert(`INSERT INTO vendors (name) VALUES ('V')`)
	req := insert(`INSERT INTO requisitions (title, requester, status) VALUES ('R', $1, 'Pending Approval')`, asker)
	no := "BILL-" + uuid.NewString()
	invoice := insert(`INSERT INTO invoices (invoice_no, vendor_id, status) VALUES ($1, $2, 'Pending Approval')`, no, vendor)
	onInvoice, onReq := attach("invoice", invoice), attach("requisition", req)
	post := func(kind, ref string) string {
		return `{"ownerType":"` + kind + `","ownerRef":"` + ref + `","filename":"a.pdf"}`
	}

	for _, c := range []struct {
		name, email  string
		perms        []string
		method, path string
		body         string
		want         int
	}{
		{"supplier lists", "s@x", supplier, "GET", "/attachments?ownerRef=" + invoice, "", 404},
		{"supplier opens", "s@x", supplier, "GET", "/attachments/" + onInvoice + "/url", "", 404},
		{"supplier adds", "s@x", supplier, "POST", "/attachments", post("invoice", invoice), 403},
		{"supplier deletes", "s@x", supplier, "DELETE", "/attachments/" + onInvoice, "", 404},
		{"supplier on a requisition in their name", asker, supplier, "GET", "/attachments/" + onReq + "/url", "", 404},
		{"another employee", "e@x", employee, "GET", "/attachments?ownerType=requisition&ownerRef=" + req, "", 404},
		{"requester lists own", strings.ToUpper(asker), employee, "GET", "/attachments?ownerType=requisition&ownerRef=" + req, "", 200},
		{"requester opens own", asker, employee, "GET", "/attachments/" + onReq + "/url", "", 200},
		{"requester adds to own", asker, employee, "POST", "/attachments", post("requisition", req), 201},
		{"requester on an invoice", asker, employee, "GET", "/attachments/" + onInvoice + "/url", "", 404},
		{"viewer lists", "v@x", viewer, "GET", "/attachments?ownerRef=" + invoice, "", 200},
		{"viewer opens", "v@x", viewer, "GET", "/attachments/" + onInvoice + "/url", "", 200},
		{"viewer adds", "v@x", viewer, "POST", "/attachments", post("invoice", invoice), 403},
		{"viewer deletes", "v@x", viewer, "DELETE", "/attachments/" + onInvoice, "", 404},
		{"clerk adds", "c@x", apClerk, "POST", "/attachments", post("invoice", invoice), 201},
		{"clerk adds to another kind", "c@x", apClerk, "POST", "/attachments", post("purchase-order", invoice), 403},
		{"clerk deletes", "c@x", apClerk, "DELETE", "/attachments/" + onInvoice, "", 204},
		{"missing", "c@x", apClerk, "GET", "/attachments/" + uuid.NewString() + "/url", "", 404},
	} {
		if got := call(c.email, c.perms, c.method, c.path, c.body); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	if len(files.deleted) != 1 {
		t.Fatalf("stored files deleted = %v", files.deleted)
	}

	// Files on an approved invoice stay, including ones filed by its number.
	if _, err := pool.Exec(ctx, `UPDATE invoices SET status = 'Approved' WHERE id = $1`, invoice); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{invoice, no} {
		if got := call("c@x", apClerk, "DELETE", "/attachments/"+attach("invoice", ref), ""); got != http.StatusConflict {
			t.Errorf("delete on approved invoice by %s: %d", ref, got)
		}
	}
	if len(files.deleted) != 1 {
		t.Fatalf("an approved invoice's file was deleted: %v", files.deleted)
	}
	// Each kind's lookup is valid SQL against the real tables.
	gc, _ := gin.CreateTestContext(httptest.NewRecorder())
	gc.Request = httptest.NewRequest("GET", "/", nil)
	for kind := range attachmentOwners {
		if _, err := a.attachmentSettled(gc, kind, uuid.NewString()); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
}
