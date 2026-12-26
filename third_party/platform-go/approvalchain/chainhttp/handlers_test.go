package chainhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

func router(t *testing.T) *gin.Engine {
	t.Helper()
	url := os.Getenv("CHAINSTORE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("CHAINSTORE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	st, err := chainstore.New(pool, "t-http", []chainstore.Default{{
		MovesMoney: true,
		Chain: approvalchain.Chain{Key: "payment", TerminalLabel: "Paid", Desks: []approvalchain.Desk{
			{Key: "accounts", Groups: []string{"accounts-assistant"}},
			{Key: "finance", Groups: []string{"finance"}, StatusLabel: "Paid"},
		}},
	}}, chainstore.WithRefresh(0))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"approval_chain_changes", "approval_chain_desks", "approval_chains"} {
		if _, err := pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE service = 't-http'"); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := &Handlers{
		Store:           st,
		ActorID:         func(c *gin.Context) string { return c.GetHeader("X-Test-User") },
		MayConfirmMoney: func(c *gin.Context) bool { return c.GetHeader("X-Test-CFO") == "yes" },
	}
	h.MountRead(r)
	h.MountAdmin(r)
	return r
}

func call(r *gin.Engine, method, path, user string, body any, hdr ...string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestChangeAChainOverHTTP(t *testing.T) {
	r := router(t)
	if w := call(r, "GET", "/approval-chains/payment", "", nil); w.Code != 200 {
		t.Fatalf("read active: %d %s", w.Code, w.Body)
	}
	body := map[string]any{
		"label": "Accounts → CFO → Paid", "terminalLabel": "Paid", "note": "CFO signs from 5M",
		"desks": []map[string]any{
			{"key": "accounts", "label": "Accounts Assistant", "groups": []string{"accounts-assistant"}},
			{"key": "cfo", "label": "CFO", "groups": []string{"finance-cfo"}, "minValue": 5000000},
			{"key": "finance", "label": "Finance", "groups": []string{"finance"}, "statusLabel": "Paid"},
		},
	}
	if w := call(r, "PUT", "/admin/approval-chains/payment", "", body); w.Code != 401 {
		t.Fatalf("anonymous draft: %d", w.Code)
	}
	if w := call(r, "PUT", "/admin/approval-chains/payment", "alice@iag", body); w.Code != 200 {
		t.Fatalf("draft: %d %s", w.Code, w.Body)
	}
	if w := call(r, "POST", "/admin/approval-chains/payment/confirm", "alice@iag", nil, "X-Test-CFO", "yes"); w.Code != 409 {
		t.Fatalf("self-confirm on a money chain: %d", w.Code)
	}
	if w := call(r, "POST", "/admin/approval-chains/payment/confirm", "bob@iag", nil); w.Code != 403 {
		t.Fatalf("confirm without the money right: %d", w.Code)
	}
	w := call(r, "POST", "/admin/approval-chains/payment/confirm", "bob@iag", map[string]string{"note": "ok"}, "X-Test-CFO", "yes")
	if w.Code != 200 {
		t.Fatalf("confirm: %d %s", w.Code, w.Body)
	}
	var def chainstore.Definition
	_ = json.Unmarshal(w.Body.Bytes(), &def)
	if def.Version != 2 || len(def.Desks) != 3 || def.ConfirmedBy != "bob@iag" {
		t.Fatalf("confirmed %+v", def)
	}
	if w := call(r, "GET", "/approval-chains/payment?version=1", "", nil); w.Code != 200 {
		t.Fatalf("old version for a pinned request: %d", w.Code)
	}
	if w := call(r, "GET", "/admin/approval-chains/payment/history", "", nil); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"confirmed"`)) {
		t.Fatalf("history: %d %s", w.Code, w.Body)
	}
}

func TestHTTPErrors(t *testing.T) {
	r := router(t)
	bad := map[string]any{"desks": []map[string]any{{"key": "accounts", "groups": []string{}}}}
	if w := call(r, "PUT", "/admin/approval-chains/payment", "a@iag", bad); w.Code != 400 {
		t.Fatalf("desk nobody holds: %d %s", w.Code, w.Body)
	}
	if w := call(r, "PUT", "/admin/approval-chains/nope", "a@iag", bad); w.Code != 404 {
		t.Fatalf("unknown chain: %d", w.Code)
	}
	if w := call(r, "POST", "/admin/approval-chains/payment/confirm", "a@iag", nil); w.Code != 409 {
		t.Fatalf("confirm with no draft: %d", w.Code)
	}
	if w := call(r, "DELETE", "/admin/approval-chains/payment/draft", "a@iag", nil); w.Code != 409 {
		t.Fatalf("discard with no draft: %d", w.Code)
	}
	if w := call(r, "GET", "/approval-chains/payment?version=99", "", nil); w.Code != 404 {
		t.Fatalf("missing version: %d", w.Code)
	}
}
