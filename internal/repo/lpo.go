package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/lpo"
	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/notifyclient"
)

// The purchase order document (LPO), migration 069.
//
// An order is issued when it becomes Approved. issueOrder then writes down
// everything the document prints, in the same transaction, as the next
// revision. From there on the document is made from that copy, so what a
// supplier downloads next year is what they were sent. Nothing is saved for an
// order that is not approved: staff can print it, marked as a draft.

// Settings printed on an LPO (Settings, Supplier rules). All blank as shipped.
const (
	SettingLPOCompany         = "lpo.company_name"
	SettingLPOAddress         = "lpo.company_address"
	SettingLPOTIN             = "lpo.company_tin"
	SettingLPOPhone           = "lpo.company_phone"
	SettingLPOEmail           = "lpo.company_email"
	SettingLPOLogo            = "lpo.company_logo" // data:image/png;base64,… or jpeg
	SettingLPOVAT             = "lpo.vat"          // "", inclusive, exclusive, exempt
	SettingLPOConditions      = "lpo.conditions"
	SettingLPODeliveryAddress = "lpo.delivery_address" // used when an order names none
	SettingLPODeliveryContact = "lpo.delivery_contact"
	SettingLPODeliveryPhone   = "lpo.delivery_phone"
	SettingLPORequireDelivery = "lpo.require_delivery" // refuse approval without an address
)

func lpoSettingDefs() []settingDef {
	return []settingDef{
		{SettingLPOCompany, "", kindLine},
		{SettingLPOAddress, "", kindText},
		{SettingLPOTIN, "", kindLine},
		{SettingLPOPhone, "", kindLine},
		{SettingLPOEmail, "", kindEmail},
		{SettingLPOLogo, "", kindLogo},
		{SettingLPOVAT, "", kindVAT},
		{SettingLPOConditions, "", kindLongText},
		{SettingLPODeliveryAddress, "", kindText},
		{SettingLPODeliveryContact, "", kindLine},
		{SettingLPODeliveryPhone, "", kindLine},
		{SettingLPORequireDelivery, "off", kindOnOff},
	}
}

const (
	maxLogoBytes  = 300 << 10
	maxLogoPixels = 2000
)

// cleanText keeps printable text and line breaks, up to max characters.
func cleanText(what, v string, max int, oneLine bool) (string, error) {
	v = strings.ReplaceAll(strings.ReplaceAll(v, "\r\n", "\n"), "\r", "\n")
	v = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' && !oneLine {
			return r
		}
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, v))
	if n := utf8.RuneCountInString(v); n > max {
		return "", fmt.Errorf("%w: %s is %d characters long; the most is %d", ErrInvalidArgument, what, n, max)
	}
	return v, nil
}

// decodeLogo reads a data URL and returns the picture in a form the PDF
// library can always draw: it cannot read interlaced or 16-bit PNGs.
func decodeLogo(v string) (mime string, img []byte, err error) {
	bad := fmt.Errorf("%w: the logo must be a PNG or JPEG picture", ErrInvalidArgument)
	head, data, ok := strings.Cut(v, ",")
	if !ok || (head != "data:image/png;base64" && head != "data:image/jpeg;base64") {
		return "", nil, bad
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data))
	if err != nil {
		return "", nil, bad
	}
	if len(raw) > maxLogoBytes {
		return "", nil, fmt.Errorf("%w: the logo is too large; use a picture under 300 KB", ErrInvalidArgument)
	}
	conf, kind, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (kind != "png" && kind != "jpeg") {
		return "", nil, bad
	}
	if conf.Width < 1 || conf.Height < 1 || conf.Width > maxLogoPixels || conf.Height > maxLogoPixels {
		return "", nil, fmt.Errorf("%w: the logo must be at most %d by %d pixels", ErrInvalidArgument, maxLogoPixels, maxLogoPixels)
	}
	pic, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return "", nil, bad
	}
	var out bytes.Buffer
	if kind == "jpeg" {
		if err := jpeg.Encode(&out, pic, &jpeg.Options{Quality: 92}); err != nil {
			return "", nil, err
		}
		return "image/jpeg", out.Bytes(), nil
	}
	flat := image.NewNRGBA(pic.Bounds())
	for y := pic.Bounds().Min.Y; y < pic.Bounds().Max.Y; y++ {
		for x := pic.Bounds().Min.X; x < pic.Bounds().Max.X; x++ {
			flat.Set(x, y, pic.At(x, y))
		}
	}
	if err := png.Encode(&out, flat); err != nil {
		return "", nil, err
	}
	return "image/png", out.Bytes(), nil
}

// PODelivery is where an order goes. nil leaves a field as it is.
type PODelivery struct {
	Address *string
	Contact *string
	Phone   *string
}

func applyPODelivery(ctx context.Context, tx pgx.Tx, poID string, d PODelivery) error {
	for _, f := range []struct {
		col, what string
		v         *string
		max       int
		oneLine   bool
	}{
		{"delivery_address", "the delivery address", d.Address, 500, false},
		{"delivery_contact", "the delivery contact", d.Contact, 120, true},
		{"delivery_phone", "the delivery phone", d.Phone, 60, true},
	} {
		if f.v == nil {
			continue
		}
		v, err := cleanText(f.what, *f.v, f.max, f.oneLine)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET `+f.col+` = $2 WHERE id::text = $1`, poID, v); err != nil {
			return err
		}
	}
	return nil
}

// fillDefaultDelivery gives an order with no delivery address the company's
// usual one, with whom to ask for there. Not once someone has signed: they did
// not see it.
func fillDefaultDelivery(ctx context.Context, tx pgx.Tx, poID string) error {
	addr, err := supplierSetting(ctx, tx, SettingLPODeliveryAddress)
	if err != nil || addr == "" {
		return err
	}
	contact, err := supplierSetting(ctx, tx, SettingLPODeliveryContact)
	if err != nil {
		return err
	}
	phone, err := supplierSetting(ctx, tx, SettingLPODeliveryPhone)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE purchase_orders SET delivery_address = $2,
		       delivery_contact = CASE WHEN delivery_contact = '' AND delivery_phone = '' THEN $3 ELSE delivery_contact END,
		       delivery_phone   = CASE WHEN delivery_contact = '' AND delivery_phone = '' THEN $4 ELSE delivery_phone END
		WHERE id::text = $1 AND delivery_address = ''
		  AND NOT EXISTS (SELECT 1 FROM purchase_order_approvals a WHERE a.po_id = purchase_orders.id AND a.decision = 'approved' AND a.voided_at IS NULL)`,
		poID, addr, contact, phone)
	return err
}

// requireDelivery fills in the usual address, then refuses an order that still
// has none when the company asks for one.
func requireDelivery(ctx context.Context, tx pgx.Tx, poID string) error {
	if err := fillDefaultDelivery(ctx, tx, poID); err != nil {
		return err
	}
	on, err := supplierSettingOn(ctx, tx, SettingLPORequireDelivery)
	if err != nil || !on {
		return err
	}
	var addr string
	if err := tx.QueryRow(ctx, `SELECT delivery_address FROM purchase_orders WHERE id::text = $1`, poID).Scan(&addr); err != nil {
		return err
	}
	if addr == "" {
		return fmt.Errorf("%w: add a delivery address before this order is approved", ErrConflict)
	}
	return nil
}

type signerNameKey struct{}

// WithSignerName carries the signed-in person's name to the signature they are
// about to write. An email address is not a name and is dropped: it would be
// printed on a document that leaves the company.
func WithSignerName(ctx context.Context, name string) context.Context {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || strings.Contains(name, "@") || utf8.RuneCountInString(name) > 120 {
		return ctx
	}
	return context.WithValue(ctx, signerNameKey{}, name)
}

func signerName(ctx context.Context) string {
	n, _ := ctx.Value(signerNameKey{}).(string)
	return n
}

func businessDay(t time.Time) string { return t.In(BusinessLocation()).Format("2006-01-02") }

// buildOrderDoc reads an order as it would be printed now. It also returns the
// supplier and the status.
func (p *Procurement) buildOrderDoc(ctx context.Context, q querier, poID string) (d lpo.Doc, vendorID, status string, err error) {
	var created, expected *time.Time
	err = q.QueryRow(ctx, `
		SELECT COALESCE(po.doc_no, ''), po.title, po.total::float8, COALESCE(po.currency, ''), po.status, po.vendor_id::text,
		       po.created_at, po.expected_date, COALESCE(po.payment_terms, ''), COALESCE(po.payment_method, ''),
		       po.delivery_address, po.delivery_contact, po.delivery_phone,
		       COALESCE(NULLIF(btrim(v.legal_name), ''), v.name), COALESCE(v.tin, ''), COALESCE(v.contact, ''),
		       COALESCE(v.email, ''), COALESCE(v.phone, ''), COALESCE(v.country, '')
		  FROM purchase_orders po JOIN vendors v ON v.id = po.vendor_id
		 WHERE po.id::text = $1`, poID).Scan(
		&d.Number, &d.Title, &d.Total, &d.Currency, &status, &vendorID, &created, &expected, &d.PaymentTerms, &d.PaymentMethod,
		&d.DeliveryAddress, &d.DeliveryContact, &d.DeliveryPhone,
		&d.Supplier.Name, &d.Supplier.TIN, &d.Supplier.Contact, &d.Supplier.Email, &d.Supplier.Phone, &d.Supplier.Country)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return
	}
	d.Currency = currencyOrBase(d.Currency)
	if created != nil {
		d.Date = created.UTC().Format("2006-01-02")
	}
	if expected != nil {
		d.RequiredBy = expected.UTC().Format("2006-01-02")
	}
	for key, to := range map[string]*string{
		SettingLPOCompany: &d.Company.Name, SettingLPOAddress: &d.Company.Address, SettingLPOTIN: &d.Company.TIN,
		SettingLPOPhone: &d.Company.Phone, SettingLPOEmail: &d.Company.Email,
		SettingLPOVAT: &d.VAT, SettingLPOConditions: &d.Conditions,
	} {
		if *to, err = supplierSetting(ctx, q, key); err != nil {
			return
		}
	}

	rows, err := q.Query(ctx, `
		SELECT COALESCE(NULLIF(btrim(l.description), ''), i.name, ''), COALESCE(i.sku, ''),
		       COALESCE(NULLIF(btrim(l.uom), ''), i.uom, ''), l.qty::float8, l.unit_price::float8
		  FROM po_lines l LEFT JOIN items i ON i.id = l.item_id
		 WHERE l.po_id::text = $1 ORDER BY l.id`, poID)
	if err != nil {
		return
	}
	for rows.Next() {
		var l lpo.Line
		if err = rows.Scan(&l.Description, &l.Code, &l.Unit, &l.Qty, &l.Price); err != nil {
			rows.Close()
			return
		}
		d.Lines = append(d.Lines, l)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return
	}

	rows, err = q.Query(ctx, `
		SELECT COALESCE(NULLIF(btrim(t.label), ''), 'Approver ' || a.tier), a.actor_name, a.actor, a.decided_at
		  FROM purchase_order_approvals a LEFT JOIN purchase_order_approval_tiers t ON t.tier = a.tier
		 WHERE a.po_id::text = $1 AND a.decision = 'approved' AND a.voided_at IS NULL ORDER BY a.tier`, poID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var a lpo.Approver
		var actor string
		var at time.Time
		if err = rows.Scan(&a.Role, &a.Name, &actor, &at); err != nil {
			return
		}
		a.OnBehalf = len(signerPeople(actor)) > 1
		a.At = businessDay(at)
		d.Approvers = append(d.Approvers, a)
	}
	err = rows.Err()
	return
}

// keepLogo stores the company logo once and returns its name, "" for none.
func keepLogo(ctx context.Context, tx pgx.Tx) (string, error) {
	v, err := supplierSetting(ctx, tx, SettingLPOLogo)
	if err != nil || v == "" {
		return "", err
	}
	mime, img, err := decodeLogo(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(img)
	hash := hex.EncodeToString(sum[:])
	_, err = tx.Exec(ctx, `INSERT INTO lpo_logos (hash, mime, image) VALUES ($1,$2,$3) ON CONFLICT (hash) DO NOTHING`, hash, mime, img)
	return hash, err
}

type orderIssue struct {
	id       int64
	revision int
	vendorID string
	doc      lpo.Doc
	issuedAt time.Time
}

// latestIssue is the newest issued copy, nil when the order has none.
func latestIssue(ctx context.Context, q pgQuerier, poID string) (*orderIssue, error) {
	var is orderIssue
	var raw []byte
	err := q.QueryRow(ctx, `
		SELECT id, revision, vendor_id::text, document, issued_at FROM purchase_order_issues
		WHERE po_id::text = $1 ORDER BY revision DESC LIMIT 1`, poID).Scan(&is.id, &is.revision, &is.vendorID, &raw, &is.issuedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &is, json.Unmarshal(raw, &is.doc)
}

// issueOrder writes the next revision of an approved order. The caller holds
// the order's row. issued is the day printed on it.
func (p *Procurement) issueOrder(ctx context.Context, tx pgx.Tx, poID string, issued time.Time, by string) (*orderIssue, error) {
	d, vendorID, _, err := p.buildOrderDoc(ctx, tx, poID)
	if err != nil {
		return nil, err
	}
	d.Date = businessDay(issued)
	if d.Company.LogoHash, err = keepLogo(ctx, tx); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	// An order changed before this table existed starts above 1: the supplier
	// already had an earlier version.
	is := orderIssue{vendorID: vendorID, doc: d}
	err = tx.QueryRow(ctx, `
		INSERT INTO purchase_order_issues (po_id, revision, vendor_id, document, issued_at, issued_by)
		SELECT $1::text::uuid, GREATEST(
		         (SELECT COALESCE(max(revision), 0) FROM purchase_order_issues WHERE po_id = $1::text::uuid),
		         (SELECT count(*) FROM audit_entries WHERE target = $1::text AND action = 'update' AND detail LIKE '%sent back for approval%')
		       ) + 1, $2::uuid, $3::jsonb, $4, $5
		RETURNING id, revision, issued_at`, poID, vendorID, string(raw), issued, auditName(by)).Scan(&is.id, &is.revision, &is.issuedAt)
	return &is, err
}

// currentIssue is the copy in force for an approved order. An order approved
// before copies were kept gets its first one here, from what is on file today.
func (p *Procurement) currentIssue(ctx context.Context, tx pgx.Tx, poID string) (*orderIssue, error) {
	is, err := latestIssue(ctx, tx, poID)
	if err != nil || is != nil {
		return is, err
	}
	at := docNow()
	var signed, created *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT (SELECT max(decided_at) FROM purchase_order_approvals WHERE po_id = po.id AND decision = 'approved' AND voided_at IS NULL),
		       po.created_at FROM purchase_orders po WHERE po.id::text = $1`, poID).Scan(&signed, &created); err != nil {
		return nil, err
	}
	if signed != nil {
		at = *signed
	} else if created != nil {
		at = *created
	}
	return p.issueOrder(ctx, tx, poID, at, "system")
}

// reissueIfReworded writes a new revision when an edit that needs no new
// approval (required date, title, terms filled in, delivery details) changed
// what an order that is already out says. It returns nil when nothing did.
func (p *Procurement) reissueIfReworded(ctx context.Context, tx pgx.Tx, poID, by string) (*orderIssue, error) {
	was, err := latestIssue(ctx, tx, poID)
	if err != nil || was == nil {
		return nil, err
	}
	now, _, status, err := p.buildOrderDoc(ctx, tx, poID)
	if err != nil || !poShippable[strings.ToLower(strings.TrimSpace(status))] {
		return nil, err
	}
	words := func(d lpo.Doc) [7]string {
		return [7]string{d.Title, d.RequiredBy, d.PaymentTerms, d.PaymentMethod, d.DeliveryAddress, d.DeliveryContact, d.DeliveryPhone}
	}
	if words(now) == words(was.doc) {
		return nil, nil
	}
	return p.issueOrder(ctx, tx, poID, docNow(), by)
}

func lpoFilename(number string, revision int, mark string) string {
	safe := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, number)
	name := "LPO-" + safe
	if revision > 1 {
		name += fmt.Sprintf("-rev%d", revision)
	}
	switch mark {
	case lpo.MarkDraft:
		name += "-draft"
	case lpo.MarkCancelled:
		name += "-cancelled"
	case lpo.MarkRejected:
		name += "-rejected"
	}
	return name + ".pdf"
}

func (p *Procurement) renderLPO(ctx context.Context, q pgQuerier, d lpo.Doc, revision int, mark string) (string, []byte, error) {
	o := lpo.Options{Revision: revision, Mark: mark}
	if d.Company.LogoHash != "" {
		err := q.QueryRow(ctx, `SELECT mime, image FROM lpo_logos WHERE hash = $1`, d.Company.LogoHash).Scan(&o.LogoMime, &o.Logo)
		if err != nil {
			return "", nil, fmt.Errorf("read the logo of order %s: %w", d.Number, err)
		}
	}
	b, err := lpo.Render(d, o)
	return lpoFilename(d.Number, revision, mark), b, err
}

// lockOrderRef finds an order by id or number and locks it.
func lockOrderRef(ctx context.Context, tx pgx.Tx, ref string) (id, status string, err error) {
	err = tx.QueryRow(ctx, `SELECT id::text, lower(btrim(status)) FROM purchase_orders WHERE id::text = $1 OR doc_no = $1 LIMIT 1 FOR UPDATE`,
		strings.TrimSpace(ref)).Scan(&id, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

// OrderLPO is the document for staff: the issued copy of an approved order, or
// the order as it stands now, marked so nobody supplies against it.
func (p *Procurement) OrderLPO(ctx context.Context, ref string) (string, []byte, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback(ctx)
	id, status, err := lockOrderRef(ctx, tx, ref)
	if err != nil {
		return "", nil, err
	}
	var is *orderIssue
	mark := lpo.MarkDraft
	switch {
	case poIssued[status]:
		mark = ""
		is, err = p.currentIssue(ctx, tx, id)
	case status == "cancelled":
		mark = lpo.MarkCancelled
		is, err = latestIssue(ctx, tx, id)
	case status == "rejected":
		mark = lpo.MarkRejected
	}
	if err != nil {
		return "", nil, err
	}
	d, rev := lpo.Doc{}, 0
	if is != nil {
		d, rev = is.doc, is.revision
	} else {
		if d, _, _, err = p.buildOrderDoc(ctx, tx, id); err != nil {
			return "", nil, err
		}
		if d.Company.LogoHash, err = keepLogo(ctx, tx); err != nil {
			return "", nil, err
		}
		d.Approvers = nil
	}
	if err := tx.Commit(ctx); err != nil {
		return "", nil, err
	}
	return p.renderLPO(ctx, p.pool, d, rev, mark)
}

// PortalLPO is the document for the supplier: only their own order, and only a
// copy that was issued to them. While a change is being approved there is
// nothing to hand out: the old terms are on their way out and the new ones are
// not agreed.
func (p *Procurement) PortalLPO(ctx context.Context, vendorID, poID string) (string, []byte, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback(ctx)
	po, err := lockVendorPO(ctx, tx, vendorID, poID)
	if err != nil {
		return "", nil, err
	}
	poID = strings.TrimSpace(poID)
	var issuedTo string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(issued_vendor_id::text, '') FROM purchase_orders WHERE id::text = $1`, poID).Scan(&issuedTo); err != nil {
		return "", nil, err
	}
	status, mark := strings.ToLower(strings.TrimSpace(po.status)), ""
	var is *orderIssue
	switch {
	case poIssued[status]:
		is, err = p.currentIssue(ctx, tx, poID)
	case !strings.EqualFold(issuedTo, strings.TrimSpace(vendorID)):
		return "", nil, ErrNotFound // never told about it
	case status == "cancelled":
		mark = lpo.MarkCancelled
		is, err = latestIssue(ctx, tx, poID)
	default:
		return "", nil, fmt.Errorf("%w: this order is being changed; the new document comes once the change is approved", ErrConflict)
	}
	if err != nil {
		return "", nil, err
	}
	if is == nil || !strings.EqualFold(is.vendorID, strings.TrimSpace(vendorID)) {
		return "", nil, ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return "", nil, err
	}
	return p.renderLPO(ctx, p.pool, is.doc, is.revision, mark)
}

// IssuedLPOFile makes the file a supplier email carries. The email may go out
// well after it was queued, so it carries the copy in force now, and fails with
// notifyclient.ErrOutdated when the supplier should no longer be sent one: the
// order was cancelled, is being changed, was deleted or moved to someone else.
func (p *Procurement) IssuedLPOFile(ctx context.Context, issueID int64) (string, []byte, error) {
	var poID, vendorID, status string
	err := p.pool.QueryRow(ctx, `
		SELECT i.po_id::text, i.vendor_id::text, COALESCE(lower(btrim(po.status)), '')
		  FROM purchase_order_issues i LEFT JOIN purchase_orders po ON po.id = i.po_id WHERE i.id = $1`, issueID).Scan(&poID, &vendorID, &status)
	if err != nil {
		return "", nil, err
	}
	now, err := latestIssue(ctx, p.pool, poID)
	if err != nil {
		return "", nil, err
	}
	if !poIssued[status] || now == nil || !strings.EqualFold(now.vendorID, vendorID) {
		return "", nil, notifyclient.ErrOutdated
	}
	return p.renderLPO(ctx, p.pool, now.doc, now.revision, "")
}

// LPOStatus is what the order page shows about the document.
type LPOStatus struct {
	Revision int        `json:"revision"` // 0 = not issued
	IssuedAt *time.Time `json:"issuedAt"`
	// To is where an email would go now. Test is set when the test address
	// takes every supplier email.
	To   []string `json:"to"`
	Test bool     `json:"test"`
	// Blocked says why it cannot be emailed, "" when it can.
	Blocked string `json:"blocked"`
}

func messageAddresses(ctx context.Context, q pgQuerier, vendorID string) (to []string, test bool, err error) {
	addr, err := supplierSetting(ctx, q, SettingMessageTestAddress)
	if err != nil {
		return nil, false, err
	}
	if addr = strings.TrimSpace(addr); addr != "" {
		return []string{addr}, true, nil
	}
	var email string
	err = q.QueryRow(ctx, `SELECT COALESCE(email, '') FROM vendors WHERE id::text = $1`, vendorID).Scan(&email)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	return notifyclient.SplitAddresses(email), false, nil
}

// lpoEmailState reports whether a locked order can be emailed now, and to whom.
func (p *Procurement) lpoEmailState(ctx context.Context, tx pgx.Tx, id, status string) (*LPOStatus, *orderIssue, error) {
	st := &LPOStatus{To: []string{}}
	var is *orderIssue
	var err error
	if poIssued[status] {
		is, err = p.currentIssue(ctx, tx, id)
	} else {
		is, err = latestIssue(ctx, tx, id)
	}
	if err != nil {
		return nil, nil, err
	}
	if is != nil {
		st.Revision, st.IssuedAt = is.revision, &is.issuedAt
	}
	if !poIssued[status] {
		st.Blocked = "The order is not approved."
		return st, is, nil
	}
	if st.To, st.Test, err = messageAddresses(ctx, tx, is.vendorID); err != nil {
		return nil, nil, err
	}
	on, err := supplierSettingOn(ctx, tx, settingMessagePrefix+MsgOrderLPO)
	if err != nil {
		return nil, nil, err
	}
	var waiting bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM supplier_messages WHERE subject_type = 'purchase_order' AND subject_id = $1 AND status = 'pending' AND issue_id = $2)`,
		id, is.id).Scan(&waiting); err != nil {
		return nil, nil, err
	}
	switch {
	case !on:
		st.Blocked = "Emailing orders is switched off in Settings."
	case len(st.To) == 0:
		st.Blocked = "The supplier has no email address on file."
	case waiting:
		st.Blocked = "An email with this order is already waiting to go."
	}
	return st, is, nil
}

// LPOStatus reports the issued revision and whether it can be emailed.
func (p *Procurement) LPOStatus(ctx context.Context, ref string) (*LPOStatus, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	id, status, err := lockOrderRef(ctx, tx, ref)
	if err != nil {
		return nil, err
	}
	st, _, err := p.lpoEmailState(ctx, tx, id, status)
	if err != nil {
		return nil, err
	}
	return st, tx.Commit(ctx)
}

// EmailLPO queues the issued document for the supplier.
func (p *Procurement) EmailLPO(ctx context.Context, ref, by string) (*SupplierMessage, *LPOStatus, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)
	id, status, err := lockOrderRef(ctx, tx, ref)
	if err != nil {
		return nil, nil, err
	}
	st, is, err := p.lpoEmailState(ctx, tx, id, status)
	if err != nil {
		return nil, nil, err
	}
	if st.Blocked != "" {
		return nil, nil, fmt.Errorf("%w: %s", ErrConflict, st.Blocked)
	}
	label := is.doc.Number
	if is.revision > 1 {
		label += fmt.Sprintf(" (revision %d)", is.revision)
	}
	var m SupplierMessage
	err = tx.QueryRow(ctx, `
		INSERT INTO supplier_messages (message_type, vendor_id, subject_type, subject_id, subject_ref, title, body, created_by, issue_id)
		VALUES ($1, $2::uuid, 'purchase_order', $3, $4, $5, $6, $7, $8)
		RETURNING id, message_type, title, status, attempts, last_error, created_at, sent_at, resend_of`,
		MsgOrderLPO, is.vendorID, id, is.doc.Number, "Purchase order "+label,
		withLink(fmt.Sprintf("Please supply purchase order %s (%s).", label, is.doc.Title), supplierPortalLink("purchase-orders", id)),
		auditName(by), is.id).
		Scan(&m.ID, &m.Type, &m.Title, &m.Status, &m.Attempts, &m.LastError, &m.CreatedAt, &m.SentAt, &m.ResendOf)
	if err != nil {
		return nil, nil, err
	}
	if err := p.auditTx(ctx, tx, by, "email", id, fmt.Sprintf("purchase order document, revision %d, queued for %s", is.revision, strings.Join(st.To, ", "))); err != nil {
		return nil, nil, err
	}
	return &m, st, tx.Commit(ctx)
}

// attachPODelivery fills the delivery fields of orders already read, and
// whether each was issued.
func attachPODelivery(ctx context.Context, q querier, pos []*models.Po) error {
	if len(pos) == 0 {
		return nil
	}
	ids, byID := make([]string, 0, len(pos)), map[string][]*models.Po{}
	for _, po := range pos {
		ids = append(ids, po.ID)
		byID[po.ID] = append(byID[po.ID], po)
	}
	rows, err := q.Query(ctx, `
		SELECT id::text, delivery_address, delivery_contact, delivery_phone,
		       issued_vendor_id IS NOT NULL OR lower(btrim(status)) IN `+poIssuedSQL+`
		  FROM purchase_orders WHERE id = ANY($1::text[]::uuid[])`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, a, c, ph string
		var issued bool
		if err := rows.Scan(&id, &a, &c, &ph, &issued); err != nil {
			return err
		}
		for _, po := range byID[id] {
			po.DeliveryAddress, po.DeliveryContact, po.DeliveryPhone = a, c, ph
			po.Issued = issued
		}
	}
	return rows.Err()
}
