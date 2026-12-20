package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/notifications"
	"iag-procurement/backend/internal/notifyclient"
)

// fakeMail records every dispatch and sends nothing anywhere.
type fakeMail struct {
	mu   sync.Mutex
	sent []notifyclient.DispatchRequest
	fail func(to string) error
}

func (f *fakeMail) Dispatch(_ context.Context, r notifyclient.DispatchRequest) (*notifyclient.DispatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		if err := f.fail(r.Recipient); err != nil {
			return nil, err
		}
	}
	f.sent = append(f.sent, r)
	return &notifyclient.DispatchResult{Status: "sent"}, nil
}

func (f *fakeMail) to(addr string) (out []notifyclient.DispatchRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.sent {
		if r.Recipient == addr {
			out = append(out, r)
		}
	}
	return
}

type mailFix struct {
	p    *Procurement
	ctx  context.Context
	mail *fakeMail
	svc  *notifications.Service
}

func newMailFix(t *testing.T) *mailFix {
	p, ctx := testProcurement(t)
	mf := &mailFix{p: p, ctx: ctx, mail: &fakeMail{}}
	mf.svc = notifications.NewService(notifications.NewStore(p.pool), mf.mail)
	mf.svc.SetOrderFile(p.IssuedLPOFile) // as cmd/server does
	// Anything left pending by another test must not be sent by this one.
	p.pool.Exec(ctx, `UPDATE supplier_messages SET status = 'skipped' WHERE status = 'pending'`)
	t.Cleanup(func() {
		mf.set(map[string]string{SettingMessageTestAddress: ""})
		for _, ty := range SupplierMessageTypes {
			mf.set(map[string]string{"message." + ty: "off"})
		}
	})
	return mf
}

func (m *mailFix) set(kv map[string]string) {
	if _, err := m.p.PutSupplierSettings(m.ctx, kv, "admin@x"); err != nil {
		panic(err)
	}
}

// on switches exactly these types on, empties the queue and drops the test
// address, so each case starts from nothing.
func (m *mailFix) on(types ...string) {
	m.p.pool.Exec(m.ctx, `UPDATE supplier_messages SET status = 'skipped' WHERE status = 'pending'`)
	m.set(map[string]string{SettingMessageTestAddress: ""})
	for _, ty := range SupplierMessageTypes {
		m.set(map[string]string{"message." + ty: "off"})
	}
	for _, ty := range types {
		m.set(map[string]string{"message." + ty: "on"})
	}
}

func (m *mailFix) vendor(t *testing.T, email string) string {
	t.Helper()
	v, err := m.p.CreateVendor(m.ctx, "Supplier "+uuid.NewString()[:8], "", "Supplies", "", email, "", "UG", "", 0, "Active", "t")
	if err != nil {
		t.Fatal(err)
	}
	return v.ID
}

func (m *mailFix) count(t *testing.T, where string, args ...any) (n int) {
	t.Helper()
	if err := m.p.pool.QueryRow(m.ctx, `SELECT count(*) FROM supplier_messages WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return
}

func (m *mailFix) tender(t *testing.T, invited []string, due *time.Time, sealed bool) *models.Rfq {
	t.Helper()
	dept := uniqueDept()
	budget, _ := m.p.CreateBudget(m.ctx, "BM-"+uuid.NewString(), "FYTEST", 10_000_000, dept, "t")
	req, err := m.p.CreateRequisition(m.ctx, "Beans", dept, "req@x", "", "", nil, 10, "", budget.ID, "", "req@x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.p.ApproveRequisitionTier(m.ctx, req.ID, "boss@x", func(string) bool { return true }, ""); err != nil {
		t.Fatal(err)
	}
	item, _ := m.p.CreateItem(m.ctx, "SKU-"+uuid.NewString()[:8], "Beans", "Supplies", "kg", 0, 0, 0, "UGX", "", nil, "t")
	rfq, err := m.p.CreateRfq(m.ctx, RfqInput{Title: "Beans tender", Invited: invited, RequisitionID: req.ID, DueDate: due, Sealed: &sealed,
		Lines: []RfqLineInput{{ItemID: item.ID, Qty: 1}}}, "buyer@x")
	if err != nil {
		t.Fatal(err)
	}
	return rfq
}

// Supplier emails: off by default, written with the cause, sent after commit,
// retried, redirected in tests, and never carrying prices or rivals' names.
func TestSupplierMessages(t *testing.T) {
	mf := newMailFix(t)
	p, ctx := mf.p, mf.ctx
	a, b := mf.vendor(t, "a-"+uuid.NewString()[:6]+"@supplier.test"), mf.vendor(t, "b-"+uuid.NewString()[:6]+"@supplier.test")
	var aMail, bMail string
	p.pool.QueryRow(ctx, `SELECT email FROM vendors WHERE id::text = $1`, a).Scan(&aMail)
	p.pool.QueryRow(ctx, `SELECT email FROM vendors WHERE id::text = $1`, b).Scan(&bMail)
	due := time.Now().UTC().AddDate(0, 0, 10)

	t.Run("everything is off by default: nothing is written, nothing is sent", func(t *testing.T) {
		before := mf.count(t, "true")
		mf.tender(t, []string{a, b}, &due, false)
		if n := mf.count(t, "true"); n != before {
			t.Fatalf("%d rows queued with every type off", n-before)
		}
		if n, err := mf.svc.DispatchSupplierMessages(ctx, 50); err != nil || n != 0 || len(mf.mail.sent) != 0 {
			t.Fatalf("%d %v %v", n, err, mf.mail.sent)
		}
	})

	t.Run("with no email service connected, the log says nothing was sent", func(t *testing.T) {
		mf.on(MsgTenderInvited)
		rfq := mf.tender(t, []string{a}, &due, false)
		unconnected := notifications.NewService(notifications.NewStore(p.pool), notifyclient.Noop{})
		if n, err := unconnected.DispatchSupplierMessages(ctx, 50); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
		if n := mf.count(t, "subject_id = $1 AND status = 'skipped' AND last_error LIKE '%not connected%' AND sent_at IS NULL", rfq.ID); n != 1 {
			t.Fatalf("%d marked not sent", n)
		}
	})

	t.Run("an invitation is queued with the tender, then sent after commit; the dedupe holds", func(t *testing.T) {
		mf.on(MsgTenderInvited, MsgTenderDeadline, MsgTenderDecided, MsgTenderClosing)
		rfq := mf.tender(t, []string{a, b}, &due, false)
		if n := mf.count(t, "subject_id = $1 AND message_type = 'tender_invited' AND status = 'pending'", rfq.ID); n != 2 {
			t.Fatalf("%d invitations queued", n)
		}
		if len(mf.mail.sent) != 0 {
			t.Fatal("nothing is sent inside the request")
		}
		if n, err := mf.svc.DispatchSupplierMessages(ctx, 50); err != nil || n < 2 {
			t.Fatalf("%d %v", n, err)
		}
		got := mf.mail.to(aMail)
		if len(got) != 1 || !strings.Contains(got[0].Variables["Body"], "Beans tender") || !strings.Contains(got[0].Variables["Body"], due.Format("2 January 2006")) ||
			!strings.HasPrefix(got[0].EventID, "procurement.supplier_message.") {
			t.Fatalf("%+v", got)
		}
		// Re-sending the same invite list adds nobody and queues nothing.
		same := []string{a, b}
		if _, err := p.UpdateRfq(ctx, rfq.ID, nil, nil, nil, nil, &same, nil, nil, nil, "buyer@x"); err != nil {
			t.Fatal(err)
		}
		if n := mf.count(t, "subject_id = $1 AND message_type = 'tender_invited'", rfq.ID); n != 2 {
			t.Fatalf("%d invitations after a no-op edit", n)
		}
		// A new invitee is told; a new closing date tells those already invited.
		c := mf.vendor(t, "c-"+uuid.NewString()[:6]+"@supplier.test")
		more := []string{a, b, c}
		nd := due.AddDate(0, 0, 5)
		ndp := &nd
		if _, err := p.UpdateRfq(ctx, rfq.ID, nil, nil, &ndp, nil, &more, nil, nil, nil, "buyer@x"); err != nil {
			t.Fatal(err)
		}
		if n := mf.count(t, "subject_id = $1 AND message_type = 'tender_invited'", rfq.ID); n != 3 {
			t.Fatalf("%d invitations", n)
		}
		if n := mf.count(t, "subject_id = $1 AND message_type = 'tender_deadline_changed'", rfq.ID); n != 2 {
			t.Fatalf("%d deadline messages (the new invitee gets the invitation, not a change notice)", n)
		}
	})

	t.Run("a failure is retried, survives, and is sent once", func(t *testing.T) {
		mf.on(MsgTenderInvited)
		d := time.Now().UTC().AddDate(0, 0, 12)
		rfq := mf.tender(t, []string{a}, &d, false)
		fails := 1
		mf.mail.fail = func(string) error {
			if fails > 0 {
				fails--
				return errors.New("mail service down")
			}
			return nil
		}
		defer func() { mf.mail.fail = nil }()
		before := len(mf.mail.to(aMail))
		mf.svc.DispatchSupplierMessages(ctx, 50)
		var status string
		var attempts int
		var next time.Time
		p.pool.QueryRow(ctx, `SELECT status, attempts, next_attempt_at FROM supplier_messages WHERE subject_id = $1 AND message_type = 'tender_invited'`, rfq.ID).Scan(&status, &attempts, &next)
		if status != "pending" || attempts != 1 || !next.After(time.Now().Add(30*time.Second)) {
			t.Fatalf("after one failure: %s %d %v", status, attempts, next)
		}
		// Due again (the process "restarted" in between): it goes, once.
		p.pool.Exec(ctx, `UPDATE supplier_messages SET next_attempt_at = now() WHERE subject_id = $1`, rfq.ID)
		mf.svc.DispatchSupplierMessages(ctx, 50)
		mf.svc.DispatchSupplierMessages(ctx, 50)
		if got := len(mf.mail.to(aMail)) - before; got != 1 {
			t.Fatalf("sent %d times", got)
		}
	})

	t.Run("two dispatchers at once send each message once", func(t *testing.T) {
		mf.on(MsgTenderInvited)
		var ids []string
		for i := 0; i < 6; i++ {
			d := time.Now().UTC().AddDate(0, 0, 20+i)
			ids = append(ids, mf.tender(t, []string{a}, &d, false).ID)
		}
		before := len(mf.mail.to(aMail))
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); mf.svc.DispatchSupplierMessages(ctx, 50) }()
		}
		wg.Wait()
		if got := len(mf.mail.to(aMail)) - before; got != 6 {
			t.Fatalf("%d emails for 6 messages", got)
		}
	})

	t.Run("the test address takes every message and says whom it was for", func(t *testing.T) {
		mf.on(MsgTenderInvited)
		mf.set(map[string]string{SettingMessageTestAddress: "rehearsal@us.test"})
		d := time.Now().UTC().AddDate(0, 0, 30)
		mf.tender(t, []string{a}, &d, false)
		beforeA := len(mf.mail.to(aMail))
		mf.svc.DispatchSupplierMessages(ctx, 50)
		got := mf.mail.to("rehearsal@us.test")
		if len(got) != 1 || !strings.Contains(got[0].Variables["Body"], aMail) || len(mf.mail.to(aMail)) != beforeA {
			t.Fatalf("%+v", got)
		}
		mf.set(map[string]string{SettingMessageTestAddress: ""})
	})

	t.Run("a supplier with no address is skipped, and a type switched off meanwhile is skipped", func(t *testing.T) {
		mf.on(MsgTenderInvited)
		bare := mf.vendor(t, "")
		d := time.Now().UTC().AddDate(0, 0, 31)
		rfq := mf.tender(t, []string{bare}, &d, false)
		mf.svc.DispatchSupplierMessages(ctx, 50)
		if n := mf.count(t, "subject_id = $1 AND status = 'skipped' AND last_error LIKE '%no email%'", rfq.ID); n != 1 {
			t.Fatalf("%d", n)
		}
		d2 := time.Now().UTC().AddDate(0, 0, 32)
		rfq2 := mf.tender(t, []string{a}, &d2, false)
		mf.set(map[string]string{"message.tender_invited": "off"})
		mf.svc.DispatchSupplierMessages(ctx, 50)
		if n := mf.count(t, "subject_id = $1 AND status = 'skipped'", rfq2.ID); n != 1 {
			t.Fatalf("%d", n)
		}
	})

	t.Run("won and lost messages hold no price and no rival, and wait for the opening", func(t *testing.T) {
		mf.on(MsgTenderInvited, MsgTenderDecided, MsgOrderApproved)
		mf.set(map[string]string{SettingMessageTestAddress: ""})
		open := time.Now().UTC().AddDate(0, 0, 5)
		rfq := mf.tender(t, []string{a, b}, &open, false)
		for i, v := range []string{a, b} {
			price := 111111.0 + float64(i)*7777
			if _, err := p.CreateRfqQuote(ctx, rfq.ID, QuoteInput{VendorID: v, Currency: "UGX",
				Lines: []QuoteLineInput{{RfqLineID: rfq.Lines[0].ID, UnitPrice: price, Qty: 1}}}, "buyer@x"); err != nil {
				t.Fatal(err)
			}
		}
		mf.svc.DispatchSupplierMessages(ctx, 50) // invitations
		if n := mf.count(t, "subject_id = $1 AND message_type = 'tender_decided'", rfq.ID); n != 0 {
			t.Fatalf("%d decision messages before an award", n)
		}
		if _, err := p.AwardRfq(ctx, rfq.ID, "", a, "best price", "", nil, "buyer@x"); err != nil {
			t.Fatal(err)
		}
		if n := mf.count(t, "subject_id = $1 AND message_type = 'tender_decided'", rfq.ID); n != 2 {
			t.Fatalf("%d decision messages", n)
		}
		aBefore, bBefore := len(mf.mail.to(aMail)), len(mf.mail.to(bMail))
		mf.svc.DispatchSupplierMessages(ctx, 50)
		won, lost := mf.mail.to(aMail)[aBefore:], mf.mail.to(bMail)[bBefore:]
		if len(won) == 0 || len(lost) != 1 {
			t.Fatalf("won %d lost %d", len(won), len(lost))
		}
		var bName, aName string
		p.pool.QueryRow(ctx, `SELECT name FROM vendors WHERE id::text = $1`, b).Scan(&bName)
		p.pool.QueryRow(ctx, `SELECT name FROM vendors WHERE id::text = $1`, a).Scan(&aName)
		for _, r := range append(append([]notifyclient.DispatchRequest{}, won...), lost...) {
			text := r.Variables["Title"] + " " + r.Variables["Body"]
			for _, bad := range []string{"111111", "118888", "7777", bName, aName, "UGX"} {
				if strings.Contains(text, bad) {
					t.Errorf("%q leaked into %q", bad, text)
				}
			}
		}
		if !strings.Contains(lost[0].Variables["Body"], "not selected") {
			t.Fatalf("%q", lost[0].Variables["Body"])
		}
	})

	t.Run("a decision is held while the tender is sealed and not awarded", func(t *testing.T) {
		mf.on(MsgTenderDecided)
		future := time.Now().UTC().AddDate(0, 0, 9)
		rfq := mf.tender(t, []string{a}, &future, true)
		if _, err := p.pool.Exec(ctx, `
			INSERT INTO supplier_messages (message_type, vendor_id, subject_type, subject_id, title, body)
			VALUES ('tender_decided', $1::uuid, 'rfq', $2, 'Result', 'Your quote was not selected')`, a, rfq.ID); err != nil {
			t.Fatal(err)
		}
		before := len(mf.mail.to(aMail))
		mf.svc.DispatchSupplierMessages(ctx, 50)
		if len(mf.mail.to(aMail)) != before || mf.count(t, "subject_id = $1 AND status = 'pending'", rfq.ID) != 1 {
			t.Fatal("a sealed tender's decision left before opening")
		}
		p.pool.Exec(ctx, `UPDATE rfqs SET status = 'Awarded' WHERE id::text = $1`, rfq.ID)
		mf.svc.DispatchSupplierMessages(ctx, 50)
		if len(mf.mail.to(aMail)) != before+1 {
			t.Fatal("the decision did not go once the tender was awarded")
		}
	})

	t.Run("closing-soon is queued once per supplier and date, however often the timer runs", func(t *testing.T) {
		mf.on(MsgTenderClosing)
		soon := time.Now().UTC().AddDate(0, 0, 2)
		rfq := mf.tender(t, []string{a, b}, &soon, false)
		n1, err := p.QueueClosingSoonTenders(ctx)
		if err != nil || n1 < 2 {
			t.Fatalf("%d %v", n1, err)
		}
		n2, _ := p.QueueClosingSoonTenders(ctx)
		if n2 != 0 || mf.count(t, "subject_id = $1 AND message_type = 'tender_closing_soon'", rfq.ID) != 2 {
			t.Fatalf("second run queued %d", n2)
		}
		far := time.Now().UTC().AddDate(0, 0, 20)
		rfq2 := mf.tender(t, []string{a}, &far, false)
		p.QueueClosingSoonTenders(ctx)
		if mf.count(t, "subject_id = $1 AND message_type = 'tender_closing_soon'", rfq2.ID) != 0 {
			t.Fatal("a tender 20 days out is not closing soon")
		}
	})
}

func TestSupplierOrderAndInvoiceMessages(t *testing.T) {
	mf := newMailFix(t)
	p, ctx := mf.p, mf.ctx
	mf.on(MsgOrderApproved, MsgOrderChanged, MsgOrderCancelled, MsgInvoiceAccept, MsgInvoiceReturn, MsgInvoicePaid)

	t.Run("approved on the way in, changed after re-approval, cancelled; each once", func(t *testing.T) {
		f := p3PO(t, p, ctx, [2]float64{2, 100})
		count := func(typ string) int {
			return mf.count(t, "subject_id = $1 AND message_type = $2", f.poID, typ)
		}
		if count(MsgOrderApproved) != 1 {
			t.Fatalf("auto-approved order: %d approved messages", count(MsgOrderApproved))
		}
		l := []models.PoLine{{ItemID: f.items[0], Qty: 4, Price: 50}}
		if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, &l, nil, "t"); err != nil {
			t.Fatal(err)
		}
		if count(MsgOrderChanged) != 0 {
			t.Fatal("the supplier is told once the change is approved, not while it is being signed")
		}
		if _, _, err := p.ApprovePurchaseOrder(ctx, f.poID, "boss@x", func(string) bool { return true }, ""); err != nil {
			t.Fatal(err)
		}
		if count(MsgOrderChanged) != 1 || count(MsgOrderApproved) != 1 {
			t.Fatalf("changed %d approved %d", count(MsgOrderChanged), count(MsgOrderApproved))
		}
		cancel := "Cancelled"
		if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, &cancel, nil, nil, nil, nil, "t"); err != nil {
			t.Fatal(err)
		}
		if count(MsgOrderCancelled) != 1 {
			t.Fatalf("cancelled %d", count(MsgOrderCancelled))
		}
		var body string
		p.pool.QueryRow(ctx, `SELECT body FROM supplier_messages WHERE subject_id = $1 AND message_type = 'order_cancelled'`, f.poID).Scan(&body)
		var doc string
		p.pool.QueryRow(ctx, `SELECT doc_no FROM purchase_orders WHERE id::text = $1`, f.poID).Scan(&doc)
		if !strings.Contains(body, doc) || strings.Contains(body, f.poID) {
			t.Fatalf("the order is named by number, not id: %q", body)
		}
	})

	t.Run("an order cancelled before the supplier heard of it is no news", func(t *testing.T) {
		f := p3PO(t, p, ctx, [2]float64{1, 10})
		p.pool.Exec(ctx, `UPDATE purchase_orders SET status = 'Pending Approval' WHERE id::text = $1`, f.poID)
		cancel := "Cancelled"
		if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, &cancel, nil, nil, nil, nil, "t"); err != nil {
			t.Fatal(err)
		}
		if mf.count(t, "subject_id = $1 AND message_type = 'order_cancelled'", f.poID) != 0 {
			t.Fatal("told a supplier about an order it never had")
		}
	})

	t.Run("invoice accepted, returned with the reason, and paid once", func(t *testing.T) {
		f := p3PO(t, p, ctx, [2]float64{1, 100})
		if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 1}); err != nil {
			t.Fatal(err)
		}
		ok, err := p.SubmitSupplierInvoice(ctx, f.vendorID, SupplierInvoiceInput{PoID: f.poID, InvoiceNo: "S-" + uuid.NewString(), Amount: 50}, "s@x")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.AcceptSupplierInvoice(ctx, ok.ID, "", "buyer@x"); err != nil {
			t.Fatal(err)
		}
		bad, err := p.SubmitSupplierInvoice(ctx, f.vendorID, SupplierInvoiceInput{PoID: f.poID, InvoiceNo: "S-" + uuid.NewString(), Amount: 1}, "s@x")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.RejectSupplierInvoice(ctx, bad.ID, "wrong PO number", "buyer@x"); err != nil {
			t.Fatal(err)
		}
		var body string
		p.pool.QueryRow(ctx, `SELECT body FROM supplier_messages WHERE subject_id = $1 AND message_type = 'invoice_returned'`, bad.ID).Scan(&body)
		if !strings.Contains(body, "wrong PO number") || mf.count(t, "subject_id = $1 AND message_type = 'invoice_accepted'", ok.ID) != 1 {
			t.Fatalf("%q", body)
		}
		pay := VendorPayment{DocumentRef: *ok.InvoiceNo, VendorRef: f.vendorID, PaymentRef: "PAY-" + uuid.NewString(), Amount: 50, Currency: "UGX"}
		if err := p.RecordVendorPayment(ctx, pay); err != nil {
			t.Fatal(err)
		}
		pay.PaymentRef = "PAY-" + uuid.NewString()
		p.RecordVendorPayment(ctx, pay)
		if n := mf.count(t, "subject_id = $1 AND message_type = 'invoice_paid'", ok.ID); n != 1 {
			t.Fatalf("%d paid messages", n)
		}
	})
}

func TestSupplierMessageResend(t *testing.T) {
	mf := newMailFix(t)
	p, ctx := mf.p, mf.ctx
	mf.on(MsgOrderApproved)
	f := p3PO(t, p, ctx, [2]float64{1, 10})
	var email string
	p.pool.Exec(ctx, `UPDATE vendors SET email = $2 WHERE id::text = $1`, f.vendorID, "s-"+uuid.NewString()[:6]+"@supplier.test")
	p.pool.QueryRow(ctx, `SELECT email FROM vendors WHERE id::text = $1`, f.vendorID).Scan(&email)

	log, err := p.ListSupplierMessages(ctx, "purchase_order", f.poID)
	if err != nil || len(log.Messages) != 1 || log.LastSentAt != nil {
		t.Fatalf("%+v %v", log, err)
	}
	first := log.Messages[0]
	if _, err := p.ResendSupplierMessage(ctx, first.ID, "buyer@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("resend of one still waiting: %v", err)
	}
	mf.svc.DispatchSupplierMessages(ctx, 50)
	log, _ = p.ListSupplierMessages(ctx, "purchase_order", f.poID)
	if log.LastSentAt == nil || log.Messages[0].Status != "sent" {
		t.Fatalf("last sent time missing: %+v", log)
	}
	// By document number too.
	var doc string
	p.pool.QueryRow(ctx, `SELECT doc_no FROM purchase_orders WHERE id::text = $1`, f.poID).Scan(&doc)
	if l2, err := p.ListSupplierMessages(ctx, "purchase_order", doc); err != nil || len(l2.Messages) != 1 {
		t.Fatalf("%+v %v", l2, err)
	}
	again, err := p.ResendSupplierMessage(ctx, first.ID, "buyer@x")
	if err != nil || again.ResendOf == nil || *again.ResendOf != first.ID || again.Status != "pending" {
		t.Fatalf("%+v %v", again, err)
	}
	mf.svc.DispatchSupplierMessages(ctx, 50)
	if got := len(mf.mail.to(email)); got != 2 {
		t.Fatalf("%d emails to the supplier, want the original and the resend", got)
	}
	mf.set(map[string]string{"message.order_approved": "off"})
	if _, err := p.ResendSupplierMessage(ctx, first.ID, "buyer@x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("resend while the type is off: %v", err)
	}
	if _, err := p.ResendSupplierMessage(ctx, 999999999, "buyer@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown message: %v", err)
	}
	if _, err := p.ListSupplierMessages(ctx, "purchase_order", "PO-NOPE-"+fmt.Sprint(time.Now().UnixNano())); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown order: %v", err)
	}
}
