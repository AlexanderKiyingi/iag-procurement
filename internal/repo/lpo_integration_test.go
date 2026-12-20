package repo

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/lpo"
	"iag-procurement/backend/internal/models"
)

type lpoFix struct {
	*mailFix
	vendor1, vendor2, email1 string
	item, budget             string
}

func newLPOFix(t *testing.T) *lpoFix {
	mf := newMailFix(t)
	mf.svc.SetOrderFile(mf.p.IssuedLPOFile)
	blank := func() {
		kv := map[string]string{}
		for _, d := range lpoSettingDefs() {
			kv[d.key] = d.def
		}
		mf.set(kv)
	}
	blank()
	t.Cleanup(blank)
	f := &lpoFix{mailFix: mf, email1: "one-" + uuid.NewString()[:6] + "@supplier.test"}
	f.vendor1, f.vendor2 = mf.vendor(t, f.email1), mf.vendor(t, "two-"+uuid.NewString()[:6]+"@supplier.test")
	item, err := mf.p.CreateItem(mf.ctx, "SKU-"+uuid.NewString()[:8], "Jute bag", "Packaging", "pc", 0, 0, 0, "UGX", "", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	budget, err := mf.p.CreateBudget(mf.ctx, "LPO-"+uuid.NewString(), "FYTEST", 100_000_000, uniqueDept(), "t")
	if err != nil {
		t.Fatal(err)
	}
	f.item, f.budget = item.ID, budget.ID
	return f
}

func (f *lpoFix) order(t *testing.T, d PODelivery) *models.Po {
	t.Helper()
	po, err := f.p.CreatePurchaseOrder(f.ctx, f.vendor1, "Bags", "UGX", f.budget, "", nil,
		[]models.PoLine{{ItemID: f.item, Qty: 10, Price: 500}}, "buyer@x", POContractLink{Delivery: d})
	if err != nil {
		t.Fatal(err)
	}
	return po
}

func (f *lpoFix) approve(t *testing.T, id, name string) {
	t.Helper()
	ctx := WithSignerName(f.ctx, name)
	if _, _, err := f.p.ApprovePurchaseOrder(ctx, id, "boss-"+uuid.NewString()[:6]+"@x", func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
}

// edit patches the parts of an order an LPO prints.
func (f *lpoFix) edit(t *testing.T, id string, vendor, title, status *string, terms POPaymentTerms) *models.Po {
	t.Helper()
	po, err := f.p.UpdatePurchaseOrder(f.ctx, id, vendor, title, nil, status, nil, nil, nil, nil, "buyer@x", terms)
	if err != nil {
		t.Fatal(err)
	}
	return po
}

func (f *lpoFix) latest(t *testing.T, id string) *orderIssue {
	t.Helper()
	is, err := latestIssue(f.ctx, f.p.pool, id)
	if err != nil {
		t.Fatal(err)
	}
	return is
}

// An order is copied when it is approved, and the copy does not move.
func TestLPOIssuedCopies(t *testing.T) {
	f := newLPOFix(t)
	p, ctx := f.p, f.ctx
	f.set(map[string]string{SettingLPOCompany: "Buyer Ltd", SettingLPODeliveryAddress: "Gate 1", SettingLPODeliveryContact: "Stores"})

	po := f.order(t, PODelivery{})
	if po.DeliveryAddress != "Gate 1" || po.DeliveryContact != "Stores" {
		t.Fatalf("usual address not taken: %+v", po)
	}
	if name, pdf, err := p.OrderLPO(ctx, po.DocNo); err != nil || !strings.HasSuffix(name, "-draft.pdf") || !bytes.HasPrefix(pdf, []byte("%PDF")) {
		t.Fatalf("draft = %s, %v", name, err)
	}
	if f.latest(t, po.ID) != nil {
		t.Fatal("printing a draft saved a copy")
	}

	f.approve(t, po.ID, "Jane Doe")
	one := f.latest(t, po.ID)
	if one == nil || one.revision != 1 || len(one.doc.Approvers) != 1 || one.doc.Approvers[0].Name != "Jane Doe" || one.doc.Approvers[0].Role == "" ||
		one.doc.Company.Name != "Buyer Ltd" || one.doc.Total != 5000 || len(one.doc.Lines) != 1 || one.doc.Lines[0].Unit != "pc" || one.doc.Lines[0].Description != "Jute bag" {
		t.Fatalf("first copy = %+v", one)
	}

	// Renaming the supplier or the company leaves an issued order alone.
	oldName := one.doc.Supplier.Name
	if _, err := p.pool.Exec(ctx, `UPDATE vendors SET name = 'Renamed', legal_name = 'Renamed' WHERE id::text = $1`, f.vendor1); err != nil {
		t.Fatal(err)
	}
	f.set(map[string]string{SettingLPOCompany: "Other Ltd"})
	if name, _, err := p.OrderLPO(ctx, po.ID); err != nil || name != "LPO-"+po.DocNo+".pdf" {
		t.Fatalf("issued = %s, %v", name, err)
	}
	if again := f.latest(t, po.ID); again.revision != 1 || again.doc.Supplier.Name != oldName || again.doc.Company.Name != "Buyer Ltd" {
		t.Fatalf("copy moved: %+v", again.doc)
	}

	// Saving the same values again is not a change.
	f.edit(t, po.ID, nil, strp("Bags"), nil, POPaymentTerms{Delivery: PODelivery{Address: strp("Gate 1")}})
	if is := f.latest(t, po.ID); is.revision != 1 {
		t.Fatalf("revision = %d after saving nothing new", is.revision)
	}
	// Filling in terms needs no approval but changes the paper.
	if got := f.edit(t, po.ID, nil, nil, nil, POPaymentTerms{Terms: strp("30 days")}); got.Status != "Approved" {
		t.Fatalf("status = %s", got.Status)
	}
	if is := f.latest(t, po.ID); is.revision != 2 || is.doc.PaymentTerms != "30 days" || len(is.doc.Approvers) != 1 {
		t.Fatalf("after terms: %+v", is)
	}
	// Another address is for the approvers, and nothing is issued until they sign.
	if got := f.edit(t, po.ID, nil, nil, nil, POPaymentTerms{Delivery: PODelivery{Address: strp("Somewhere else")}}); got.Status != "Pending Approval" {
		t.Fatalf("a new address kept status %s", got.Status)
	}
	if is := f.latest(t, po.ID); is.revision != 2 {
		t.Fatalf("revision = %d before approval", is.revision)
	}
	f.approve(t, po.ID, "boss@example.test") // an email address is not a name
	if is := f.latest(t, po.ID); is.revision != 3 || is.doc.DeliveryAddress != "Somewhere else" || is.doc.Approvers[0].Name != "" {
		t.Fatalf("after re-approval: %+v", is)
	}
	f.edit(t, po.ID, nil, nil, strp("Cancelled"), POPaymentTerms{})
	if name, _, err := p.OrderLPO(ctx, po.ID); err != nil || !strings.HasSuffix(name, "-rev3-cancelled.pdf") {
		t.Fatalf("cancelled = %s, %v", name, err)
	}
	if _, _, err := p.OrderLPO(ctx, "no-such-order"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing order: %v", err)
	}
}

// Nothing the document stores may be a database id.
func TestLPOHasNoIDs(t *testing.T) {
	f := newLPOFix(t)
	po := f.order(t, PODelivery{Address: strp("Gate 1")})
	f.approve(t, po.ID, "Jane Doe")
	var raw string
	if err := f.p.pool.QueryRow(f.ctx, `SELECT document::text FROM purchase_order_issues WHERE po_id::text = $1`, po.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for what, id := range map[string]string{"order": po.ID, "supplier": f.vendor1, "item": f.item, "budget": f.budget} {
		if strings.Contains(raw, id) {
			t.Errorf("%s id is in the document", what)
		}
	}
	if strings.Contains(raw, "@x") {
		t.Error("an approver's sign-in address is in the document")
	}
}

// An order approved before copies were kept gets one the first time it is asked for.
func TestLPOForAnOlderOrder(t *testing.T) {
	f := newLPOFix(t)
	po := f.order(t, PODelivery{})
	f.approve(t, po.ID, "")
	f.p.pool.Exec(f.ctx, `DELETE FROM purchase_order_issues WHERE po_id::text = $1`, po.ID)
	for i := 0; i < 2; i++ {
		if _, _, err := f.p.PortalLPO(f.ctx, f.vendor1, po.ID); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	f.p.pool.QueryRow(f.ctx, `SELECT count(*) FROM purchase_order_issues WHERE po_id::text = $1`, po.ID).Scan(&n)
	if is := f.latest(t, po.ID); n != 1 || is.revision != 1 || is.doc.DeliveryAddress != "" {
		t.Fatalf("copies = %d, %+v", n, is)
	}
}

func TestLPODeliveryRequired(t *testing.T) {
	f := newLPOFix(t)
	f.set(map[string]string{SettingLPORequireDelivery: "on"})
	po := f.order(t, PODelivery{})
	yes := func(string) bool { return true }
	if _, _, err := f.p.ApprovePurchaseOrder(f.ctx, po.ID, "boss@x", yes, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("approved without an address: %v", err)
	}
	// Setting the usual address is enough: it is filled in at approval.
	f.set(map[string]string{SettingLPODeliveryAddress: "Gate 9"})
	f.approve(t, po.ID, "")
	if is := f.latest(t, po.ID); is.doc.DeliveryAddress != "Gate 9" {
		t.Fatalf("address = %q", is.doc.DeliveryAddress)
	}
}

// A supplier gets its own issued order and nothing else.
func TestPortalLPO(t *testing.T) {
	f := newLPOFix(t)
	get := func(vendor, id string) error { _, _, err := f.p.PortalLPO(f.ctx, vendor, id); return err }
	po := f.order(t, PODelivery{})
	if err := get(f.vendor1, po.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("not approved: %v", err)
	}
	f.approve(t, po.ID, "")
	if err := get(f.vendor1, po.ID); err != nil {
		t.Fatal(err)
	}
	if err := get(f.vendor2, po.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another supplier: %v", err)
	}
	f.edit(t, po.ID, nil, nil, nil, POPaymentTerms{Terms: strp("30 days")})
	f.edit(t, po.ID, nil, nil, nil, POPaymentTerms{Terms: strp("60 days")})
	if err := get(f.vendor1, po.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("being changed: %v", err)
	}
	f.edit(t, po.ID, &f.vendor2, nil, nil, POPaymentTerms{})
	f.approve(t, po.ID, "")
	if err := get(f.vendor1, po.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("moved away: %v", err)
	}
	if err := get(f.vendor2, po.ID); err != nil {
		t.Fatal(err)
	}
	// The answer to an order says nothing of our side of it.
	ans, err := f.p.AcknowledgePO(f.ctx, f.vendor2, po.ID, true, "", "them@x")
	if err != nil || ans.AckStatus != AckAccepted || ans.DocNo != po.DocNo {
		t.Fatalf("answer = %+v, %v", ans, err)
	}
}

// The emails about an order carry it, and never go without it.
func TestLPOEmails(t *testing.T) {
	f := newLPOFix(t)
	p, ctx := f.p, f.ctx
	run := func() {
		t.Helper()
		if _, err := f.svc.DispatchSupplierMessages(ctx, 50); err != nil {
			t.Fatal(err)
		}
	}
	due := func() {
		p.pool.Exec(ctx, `UPDATE supplier_messages SET next_attempt_at = NOW() WHERE status = 'pending'`)
	}
	f.on(MsgOrderApproved, MsgOrderChanged, MsgOrderLPO)

	po := f.order(t, PODelivery{})
	if st, err := p.LPOStatus(ctx, po.ID); err != nil || st.Blocked == "" || st.Revision != 0 {
		t.Fatalf("not approved: %+v, %v", st, err)
	}
	if _, _, err := p.EmailLPO(ctx, po.ID, "buyer@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("emailed a draft: %v", err)
	}
	f.approve(t, po.ID, "")

	// The document cannot be made: nothing goes, and it is tried again.
	f.svc.SetOrderFile(func(context.Context, int64) (string, []byte, error) { return "", nil, errors.New("broken") })
	run()
	if len(f.mail.to(f.email1)) != 0 || f.count(t, "subject_id = $1 AND status = 'pending' AND attempts = 1", po.ID) != 1 {
		t.Fatal("an order email went without its document, or was dropped")
	}
	f.svc.SetOrderFile(p.IssuedLPOFile)
	due()
	run()
	got := f.mail.to(f.email1)
	if len(got) != 1 || len(got[0].Attachments) != 1 || got[0].Attachments[0].Filename != "LPO-"+po.DocNo+".pdf" ||
		!bytes.HasPrefix(got[0].Attachments[0].Content, []byte("%PDF")) || !strings.Contains(got[0].Variables["Body"], "attached") {
		t.Fatalf("approved email = %d", len(got))
	}

	st, err := p.LPOStatus(ctx, po.DocNo)
	if err != nil || st.Blocked != "" || st.Revision != 1 || len(st.To) != 1 || st.To[0] != f.email1 || st.Test {
		t.Fatalf("status = %+v, %v", st, err)
	}
	if _, _, err := p.EmailLPO(ctx, po.ID, "buyer@x"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.EmailLPO(ctx, po.ID, "buyer@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("pressing twice queued twice: %v", err)
	}
	// The test address takes this one too.
	f.set(map[string]string{SettingMessageTestAddress: "rehearsal@x.test"})
	run()
	if len(f.mail.to(f.email1)) != 1 || len(f.mail.to("rehearsal@x.test")) != 1 {
		t.Fatal("the test address was not used")
	}
	if st, _ := p.LPOStatus(ctx, po.ID); !st.Test || st.To[0] != "rehearsal@x.test" {
		t.Fatalf("status = %+v", st)
	}
	f.set(map[string]string{SettingMessageTestAddress: ""})

	// Sending again after the order moved must not give the old supplier the new terms.
	var first int64
	p.pool.QueryRow(ctx, `SELECT min(id) FROM supplier_messages WHERE subject_id = $1`, po.ID).Scan(&first)
	f.edit(t, po.ID, &f.vendor2, nil, nil, POPaymentTerms{})
	if _, err := p.ResendSupplierMessage(ctx, first, "buyer@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("resent while being changed: %v", err)
	}
	f.approve(t, po.ID, "")
	if _, err := p.ResendSupplierMessage(ctx, first, "buyer@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("resent to the old supplier: %v", err)
	}
	run()
	if len(f.mail.to(f.email1)) != 1 {
		t.Fatal("the old supplier was sent the order again")
	}
	f.set(map[string]string{"message." + MsgOrderLPO: "off"})
	if _, _, err := p.EmailLPO(ctx, po.ID, "buyer@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("sent while switched off: %v", err)
	}
}

func TestLPOSettings(t *testing.T) {
	f := newLPOFix(t)
	logo := func(w, h int) string {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewNRGBA64(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b.Bytes())
	}
	for _, bad := range []map[string]string{
		{SettingLPOVAT: "18%"}, {SettingLPOLogo: "https://example.test/logo.png"}, {SettingLPOLogo: "data:image/png;base64,AAAA"},
		{SettingLPOLogo: "data:image/svg+xml;base64,AAAA"}, {SettingLPOLogo: logo(2001, 1)}, {SettingLPOCompany: strings.Repeat("x", 201)},
	} {
		if _, err := f.p.PutSupplierSettings(f.ctx, bad, "admin@x"); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("accepted %.60v: %v", bad, err)
		}
	}
	// A 16-bit picture, which the PDF library cannot read as it is.
	f.set(map[string]string{SettingLPOLogo: logo(40, 20), SettingLPOAddress: "Line 1\r\nLine 2", SettingLPOVAT: "Inclusive"})
	po := f.order(t, PODelivery{})
	f.approve(t, po.ID, "")
	is := f.latest(t, po.ID)
	if is.doc.Company.LogoHash == "" || is.doc.Company.Address != "Line 1\nLine 2" || lpo.VATText(is.doc.VAT) == "" {
		t.Fatalf("company = %+v", is.doc)
	}
	f.set(map[string]string{SettingLPOLogo: ""}) // the issued copy keeps its own
	if _, _, err := f.p.OrderLPO(f.ctx, po.ID); err != nil {
		t.Fatal(err)
	}
	if n := func() (n int) {
		f.p.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_entries WHERE detail LIKE '%base64%'`).Scan(&n)
		return
	}(); n != 0 {
		t.Error("the picture is in the audit trail")
	}
}
