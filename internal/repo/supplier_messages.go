package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Emails to suppliers (plan 4.3).
//
// Each fact that a supplier is told about writes a supplier_messages row inside
// the transaction that causes it, if that message type is switched on
// (supplier_settings message.<type>, off by default). The dispatcher in
// internal/notifications sends pending rows after commit, retries them, and
// survives a restart. Messages hold titles, numbers, dates and links only:
// never a price, and never another supplier's name.

// Message types, matching SupplierMessageTypes.
const (
	MsgTenderInvited  = "tender_invited"
	MsgTenderDeadline = "tender_deadline_changed"
	MsgTenderClosing  = "tender_closing_soon"
	MsgTenderDecided  = "tender_decided"
	MsgOrderApproved  = "order_approved"
	MsgOrderChanged   = "order_changed"
	MsgOrderCancelled = "order_cancelled"
	MsgOrderLPO       = "order_lpo" // a buyer pressed "Email LPO"
	MsgInvoiceAccept  = "invoice_accepted"
	MsgInvoiceReturn  = "invoice_returned"
	MsgInvoicePaid    = "invoice_paid"
)

// supplierMessageIn is one message to queue.
type supplierMessageIn struct {
	Type, VendorID, SubjectType, SubjectID, SubjectRef string
	Title, Body, DedupeKey, By                         string
	// IssueID is the issued order document the email carries, 0 for none.
	IssueID int64
}

// supplierPortalLink is where the supplier opens the record. SUPPLIER_PORTAL_URL
// is read when the message is written; unset, the message names the record
// without a link.
func supplierPortalLink(kind, id string) string {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("SUPPLIER_PORTAL_URL")), "/")
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/%s", base, kind, id)
}

func withLink(body, link string) string {
	if link == "" {
		return body
	}
	return body + "\n\nOpen it: " + link
}

// enqueueSupplierMessage records a message in the caller's transaction when
// its type is on. A repeated dedupe key is ignored.
func enqueueSupplierMessage(ctx context.Context, tx pgx.Tx, m supplierMessageIn) error {
	on, err := supplierSettingOn(ctx, tx, settingMessagePrefix+m.Type)
	if err != nil || !on {
		return err
	}
	var dedupe any
	if m.DedupeKey != "" {
		dedupe = m.DedupeKey
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO supplier_messages (message_type, vendor_id, subject_type, subject_id, subject_ref, title, body, dedupe_key, created_by, issue_id)
		VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, $9, NULLIF($10::bigint, 0))
		ON CONFLICT (dedupe_key) DO NOTHING`,
		m.Type, m.VendorID, m.SubjectType, m.SubjectID, m.SubjectRef, m.Title, m.Body, dedupe, m.By, m.IssueID)
	return err
}

func dayWords(t *time.Time) string {
	if t == nil {
		return "no closing date set"
	}
	return t.UTC().Format("2 January 2006")
}

type rfqFacts struct {
	id, docNo, title string
	due              *time.Time
}

func loadRfqFacts(ctx context.Context, tx pgx.Tx, rfqID string) (rfqFacts, error) {
	f := rfqFacts{id: rfqID}
	err := tx.QueryRow(ctx, `SELECT COALESCE(doc_no,''), title, due_date FROM rfqs WHERE id::text = $1`, rfqID).Scan(&f.docNo, &f.title, &f.due)
	return f, err
}

func rfqLabel(f rfqFacts) string {
	if f.docNo != "" {
		return fmt.Sprintf("%s (%s)", f.title, f.docNo)
	}
	return f.title
}

func (f rfqFacts) message(typ, vendorID, title, body, dedupe, by string) supplierMessageIn {
	return supplierMessageIn{Type: typ, VendorID: vendorID, SubjectType: "rfq", SubjectID: f.id, SubjectRef: f.docNo,
		Title: title, Body: withLink(body, supplierPortalLink("rfqs", f.id)), DedupeKey: dedupe, By: by}
}

// queueTenderInvites tells newly invited suppliers about a tender.
func (p *Procurement) queueTenderInvites(ctx context.Context, tx pgx.Tx, rfqID string, vendorIDs []string, by string) error {
	if len(vendorIDs) == 0 {
		return nil
	}
	f, err := loadRfqFacts(ctx, tx, rfqID)
	if err != nil {
		return err
	}
	for _, v := range vendorIDs {
		body := fmt.Sprintf("You are invited to quote on %s.\nClosing date: %s.", rfqLabel(f), dayWords(f.due))
		if err := enqueueSupplierMessage(ctx, tx, f.message(MsgTenderInvited, v, "Invitation to tender: "+f.title, body,
			"tender_invited:"+rfqID+":"+v, by)); err != nil {
			return err
		}
	}
	return nil
}

// queueTenderChanges runs after an RFQ edit: new invitees get the invitation,
// and when the closing date changed everyone who was already invited is told.
func (p *Procurement) queueTenderChanges(ctx context.Context, tx pgx.Tx, st rfqState, newInvited *[]string, dueSet bool, by string) error {
	was := map[string]bool{}
	for _, v := range st.invited {
		was[strings.ToLower(v)] = true
	}
	var added []string
	if newInvited != nil {
		for _, v := range *newInvited {
			if !was[strings.ToLower(strings.TrimSpace(v))] {
				added = append(added, strings.TrimSpace(v))
			}
		}
	}
	if err := p.queueTenderInvites(ctx, tx, st.id, added, by); err != nil {
		return err
	}
	if !dueSet {
		return nil
	}
	f, err := loadRfqFacts(ctx, tx, st.id)
	if err != nil {
		return err
	}
	same := (st.due == nil && f.due == nil) || (st.due != nil && f.due != nil && st.due.UTC().Format("2006-01-02") == f.due.UTC().Format("2006-01-02"))
	if same {
		return nil
	}
	skip := map[string]bool{}
	for _, v := range added {
		skip[strings.ToLower(v)] = true
	}
	for _, v := range st.invited {
		if skip[strings.ToLower(v)] {
			continue
		}
		body := fmt.Sprintf("The closing date for %s is now %s.", rfqLabel(f), dayWords(f.due))
		// One message per new date, so changing it twice tells them twice.
		if err := enqueueSupplierMessage(ctx, tx, f.message(MsgTenderDeadline, v, "New closing date: "+f.title, body,
			"tender_deadline_changed:"+st.id+":"+v+":"+dayWords(f.due), by)); err != nil {
			return err
		}
	}
	return nil
}

// queueTenderDecided tells every supplier that quoted whether it won. The text
// carries no price and no other supplier's name.
func (p *Procurement) queueTenderDecided(ctx context.Context, tx pgx.Tx, rfqID string, winners []string, by string) error {
	f, err := loadRfqFacts(ctx, tx, rfqID)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT vendor_id::text FROM rfq_quotes WHERE rfq_id::text = $1`, rfqID)
	if err != nil {
		return err
	}
	var quoted []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		quoted = append(quoted, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range quoted {
		title, body := "Tender result: "+f.title, fmt.Sprintf("Thank you for quoting on %s. Your quote was not selected this time.", rfqLabel(f))
		if slices.Contains(winners, v) {
			body = fmt.Sprintf("Your quote on %s was successful. A purchase order will follow.", rfqLabel(f))
		}
		if err := enqueueSupplierMessage(ctx, tx, f.message(MsgTenderDecided, v, title, body, "tender_decided:"+rfqID+":"+v, by)); err != nil {
			return err
		}
	}
	return nil
}

// queueOrderMessage tells the order's supplier it was approved, changed or
// cancelled. A change or cancellation is only news to a supplier that was told
// about the approval, so the caller says whether it had been approved.
func (p *Procurement) queueOrderMessage(ctx context.Context, tx pgx.Tx, poID, typ, dedupe, by string, issueID int64) error {
	var vendorID, docNo, title string
	err := tx.QueryRow(ctx, `SELECT vendor_id::text, COALESCE(doc_no,''), title FROM purchase_orders WHERE id::text = $1`, poID).Scan(&vendorID, &docNo, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	verb := map[string]string{MsgOrderApproved: "has been approved", MsgOrderChanged: "has been changed", MsgOrderCancelled: "has been cancelled"}[typ]
	return enqueueSupplierMessage(ctx, tx, supplierMessageIn{
		Type: typ, VendorID: vendorID, SubjectType: "purchase_order", SubjectID: poID, SubjectRef: docNo,
		Title:     fmt.Sprintf("Order %s %s", docNo, verb),
		Body:      withLink(fmt.Sprintf("Purchase order %s (%s) %s.", docNo, title, verb), supplierPortalLink("purchase-orders", poID)),
		DedupeKey: dedupe, By: by, IssueID: issueID})
}

// queueOrderApproved runs when an order becomes Approved. The first time that
// is "approved"; an order that was sent back for approval after a change
// (UpdatePurchaseOrder) and approved again is "changed", so the supplier hears
// about the new terms once they are final, not while they are still being signed.
func (p *Procurement) queueOrderApproved(ctx context.Context, tx pgx.Tx, poID, by string) error {
	if err := requireDelivery(ctx, tx, poID); err != nil {
		return err
	}
	issue, err := p.issueOrder(ctx, tx, poID, docNow(), by)
	if err != nil {
		return err
	}
	// From here the order is the supplier's to see (migration 068).
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET issued_vendor_id = vendor_id WHERE id::text = $1`, poID); err != nil {
		return err
	}
	var times int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE target = $1 AND action = 'update' AND detail LIKE '%sent back for approval%'`, poID).Scan(&times); err != nil {
		return err
	}
	if times > 0 {
		return p.queueOrderMessage(ctx, tx, poID, MsgOrderChanged, fmt.Sprintf("order_changed:%s:%d", poID, times), by, issue.id)
	}
	return p.queueOrderMessage(ctx, tx, poID, MsgOrderApproved, "order_approved:"+poID, by, issue.id)
}

// queueInvoiceMessage tells a supplier what became of an invoice. reason is
// shown for a returned invoice.
func (p *Procurement) queueInvoiceMessage(ctx context.Context, tx pgx.Tx, invID, typ, reason, by string) error {
	var vendorID, no string
	err := tx.QueryRow(ctx, `SELECT vendor_id::text, invoice_no FROM invoices WHERE id::text = $1`, invID).Scan(&vendorID, &no)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var body, title string
	switch typ {
	case MsgInvoiceAccept:
		title, body = fmt.Sprintf("Invoice %s accepted", no), fmt.Sprintf("Your invoice %s was accepted and is being checked for payment.", no)
	case MsgInvoiceReturn:
		title, body = fmt.Sprintf("Invoice %s returned", no), fmt.Sprintf("Your invoice %s was returned.\nReason: %s", no, reason)
	case MsgInvoicePaid:
		title, body = fmt.Sprintf("Invoice %s paid", no), fmt.Sprintf("Your invoice %s has been paid.", no)
	}
	dedupe := ""
	if typ == MsgInvoicePaid {
		dedupe = "invoice_paid:" + invID
	}
	return enqueueSupplierMessage(ctx, tx, supplierMessageIn{Type: typ, VendorID: vendorID, SubjectType: "invoice", SubjectID: invID, SubjectRef: no,
		Title: title, Body: withLink(body, supplierPortalLink("invoices", invID)), DedupeKey: dedupe, By: by})
}

// QueueClosingSoonTenders queues "closes in 2 days" for every invited supplier
// of an open tender whose closing date is today, tomorrow or the day after.
// It is meant for a timer: the dedupe key (tender, supplier, date) makes a
// second copy of the service, or the next tick, queue nothing new. It reports
// how many messages it queued.
func (p *Procurement) QueueClosingSoonTenders(ctx context.Context) (int, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	on, err := supplierSettingOn(ctx, tx, settingMessagePrefix+MsgTenderClosing)
	if err != nil || !on {
		return 0, err
	}
	today := today()
	rows, err := tx.Query(ctx, `
		SELECT r.id::text, v::text FROM rfqs r, unnest(r.invited_vendor_ids) AS v
		 WHERE lower(r.status) = 'open' AND r.due_date BETWEEN $1::date AND $2::date`, today, today.AddDate(0, 0, 2))
	if err != nil {
		return 0, err
	}
	type pair struct{ rfq, vendor string }
	var due []pair
	for rows.Next() {
		var x pair
		if err := rows.Scan(&x.rfq, &x.vendor); err != nil {
			rows.Close()
			return 0, err
		}
		due = append(due, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var before int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM supplier_messages WHERE message_type = $1`, MsgTenderClosing).Scan(&before); err != nil {
		return 0, err
	}
	for _, x := range due {
		f, err := loadRfqFacts(ctx, tx, x.rfq)
		if err != nil {
			return 0, err
		}
		body := fmt.Sprintf("%s closes on %s. Quotes sent after that cannot be accepted.", rfqLabel(f), dayWords(f.due))
		if err := enqueueSupplierMessage(ctx, tx, f.message(MsgTenderClosing, x.vendor, "Closing soon: "+f.title, body,
			"tender_closing_soon:"+x.rfq+":"+x.vendor+":"+f.due.UTC().Format("2006-01-02"), "system")); err != nil {
			return 0, err
		}
	}
	var after int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM supplier_messages WHERE message_type = $1`, MsgTenderClosing).Scan(&after); err != nil {
		return 0, err
	}
	return after - before, tx.Commit(ctx)
}

// SupplierMessage is a message as staff see it.
type SupplierMessage struct {
	ID        int64      `json:"id"`
	Type      string     `json:"type"`
	Title     string     `json:"title"`
	Status    string     `json:"status"`
	Attempts  int        `json:"attempts"`
	LastError string     `json:"lastError,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	SentAt    *time.Time `json:"sentAt,omitempty"`
	ResendOf  *int64     `json:"resendOf,omitempty"`
}

// SupplierMessageLog is what staff see on an order or tender.
type SupplierMessageLog struct {
	LastSentAt *time.Time        `json:"lastSentAt"`
	Messages   []SupplierMessage `json:"messages"`
}

// ListSupplierMessages lists the messages about one record, newest first.
// subjectType is rfq, purchase_order or invoice; the record may be given by
// id or document number.
func (p *Procurement) ListSupplierMessages(ctx context.Context, subjectType, ref string) (*SupplierMessageLog, error) {
	id, err := p.resolveMessageSubject(ctx, subjectType, ref)
	if err != nil {
		return nil, err
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, message_type, title, status, attempts, last_error, created_at, sent_at, resend_of
		  FROM supplier_messages WHERE subject_type = $1 AND subject_id = $2 ORDER BY id DESC`, subjectType, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &SupplierMessageLog{Messages: []SupplierMessage{}}
	for rows.Next() {
		var m SupplierMessage
		if err := rows.Scan(&m.ID, &m.Type, &m.Title, &m.Status, &m.Attempts, &m.LastError, &m.CreatedAt, &m.SentAt, &m.ResendOf); err != nil {
			return nil, err
		}
		if m.SentAt != nil && (out.LastSentAt == nil || m.SentAt.After(*out.LastSentAt)) {
			out.LastSentAt = m.SentAt
		}
		out.Messages = append(out.Messages, m)
	}
	return out, rows.Err()
}

func (p *Procurement) resolveMessageSubject(ctx context.Context, subjectType, ref string) (string, error) {
	q := map[string]string{
		"rfq":            `SELECT id::text FROM rfqs WHERE id::text = $1 OR doc_no = $1`,
		"purchase_order": `SELECT id::text FROM purchase_orders WHERE id::text = $1 OR doc_no = $1`,
		"invoice":        `SELECT id::text FROM invoices WHERE id::text = $1 OR invoice_no = $1`,
	}[subjectType]
	if q == "" {
		return "", fmt.Errorf("%w: unknown record type", ErrInvalidArgument)
	}
	var id string
	err := p.pool.QueryRow(ctx, q, strings.TrimSpace(ref)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// SupplierMessageSubject says what a message is about, so a handler can check
// the caller may act on that kind of record.
func (p *Procurement) SupplierMessageSubject(ctx context.Context, id int64) (string, error) {
	var t string
	err := p.pool.QueryRow(ctx, `SELECT subject_type FROM supplier_messages WHERE id = $1`, id).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return t, err
}

// ResendSupplierMessage queues the same message again. It is refused while that
// message type is switched off, and while the earlier one is still waiting to go.
func (p *Procurement) ResendSupplierMessage(ctx context.Context, id int64, by string) (*SupplierMessage, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var typ, status, vendorID, subjectID string
	err = tx.QueryRow(ctx, `SELECT message_type, status, vendor_id::text, subject_id FROM supplier_messages WHERE id = $1 FOR UPDATE`, id).Scan(&typ, &status, &vendorID, &subjectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if on, err := supplierSettingOn(ctx, tx, settingMessagePrefix+typ); err != nil {
		return nil, err
	} else if !on {
		return nil, fmt.Errorf("%w: supplier emails of this kind are switched off", ErrConflict)
	}
	if status == "pending" {
		return nil, fmt.Errorf("%w: this message is still waiting to be sent", ErrConflict)
	}
	// An email that carries the order carries the copy in force now, and only
	// to the supplier who holds the order now.
	var issueID int64
	if typ == MsgOrderApproved || typ == MsgOrderChanged || typ == MsgOrderLPO {
		poID, poStatus, err := lockOrderRef(ctx, tx, subjectID)
		if err != nil {
			return nil, err
		}
		if !poIssued[poStatus] {
			return nil, fmt.Errorf("%w: the order is not approved, so it cannot be sent", ErrConflict)
		}
		is, err := p.currentIssue(ctx, tx, poID)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(is.vendorID, vendorID) {
			return nil, fmt.Errorf("%w: the order has moved to another supplier", ErrConflict)
		}
		issueID = is.id
	}
	var m SupplierMessage
	err = tx.QueryRow(ctx, `
		INSERT INTO supplier_messages (message_type, vendor_id, subject_type, subject_id, subject_ref, title, body, created_by, resend_of, issue_id)
		SELECT message_type, vendor_id, subject_type, subject_id, subject_ref, title, body, $2, id, NULLIF($3::bigint, 0) FROM supplier_messages WHERE id = $1
		RETURNING id, message_type, title, status, attempts, last_error, created_at, sent_at, resend_of`, id, auditName(by), issueID).
		Scan(&m.ID, &m.Type, &m.Title, &m.Status, &m.Attempts, &m.LastError, &m.CreatedAt, &m.SentAt, &m.ResendOf)
	if err != nil {
		return nil, err
	}
	if err := p.auditTx(ctx, tx, by, "resend", fmt.Sprint(id), "supplier email queued again"); err != nil {
		return nil, err
	}
	return &m, tx.Commit(ctx)
}
