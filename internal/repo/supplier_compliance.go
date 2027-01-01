package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"iag-procurement/backend/internal/events"
)

// Supplier compliance (plan 4.1, decision E9).
//
// Which documents a supplier must keep on file depends on its category. A
// document that is missing or past its expiry date stops NEW orders, awards and
// tender invitations to that supplier once compliance_mode is "block"; orders
// already open, receipts and invoices carry on. In "warn" (the default) nothing
// is refused: the problem is written to the audit log and shown on the
// supplier's compliance page.

type supplierUse int

const (
	useOrder  supplierUse = iota // a new purchase order, or moving one to this supplier
	useAward                     // awarding a tender
	useInvite                    // inviting to a tender
)

// pgRunner is what a pool and a transaction both are.
type pgRunner interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ComplianceItem is one required document and where it stands.
type ComplianceItem struct {
	DocType  string  `json:"docType"`
	Status   string  `json:"status"` // ok | expiring | expired | missing
	Number   string  `json:"number,omitempty"`
	Expires  *string `json:"expiresOn,omitempty"`
	DaysLeft *int    `json:"daysLeft,omitempty"`
}

// blocks reports whether this item stops new work in block mode.
func (i ComplianceItem) blocks() bool { return i.Status == "expired" || i.Status == "missing" }

func (i ComplianceItem) words() string {
	label := strings.ReplaceAll(i.DocType, "_", " ")
	switch i.Status {
	case "missing":
		return label + " is not on file"
	case "expired":
		return fmt.Sprintf("%s expired on %s", label, strVal(i.Expires))
	case "expiring":
		return fmt.Sprintf("%s expires on %s", label, strVal(i.Expires))
	}
	return label
}

func strVal(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func normDocType(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "_")
}

func today() time.Time {
	n := docNow().UTC()
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
}

// supplierComplianceItems works out the state of every document the supplier's
// category requires.
func supplierComplianceItems(ctx context.Context, q pgRunner, vendorID string) ([]ComplianceItem, error) {
	var category string
	if err := q.QueryRow(ctx, `SELECT category FROM vendors WHERE id::text = $1`, vendorID).Scan(&category); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	warnDays, err := supplierSettingInt(ctx, q, SettingComplianceWarnDays)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `
		SELECT DISTINCT doc_type FROM supplier_document_requirements
		 WHERE category = '' OR lower(category) = lower($1) ORDER BY doc_type`, category)
	if err != nil {
		return nil, err
	}
	var required []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		required = append(required, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	type held struct {
		number  string
		expires *time.Time
	}
	best := map[string]held{}
	drows, err := q.Query(ctx, `SELECT doc_type, number, expires_on FROM supplier_documents WHERE vendor_id::text = $1`, vendorID)
	if err != nil {
		return nil, err
	}
	for drows.Next() {
		var t, n string
		var e *time.Time
		if err := drows.Scan(&t, &n, &e); err != nil {
			drows.Close()
			return nil, err
		}
		cur, ok := best[t]
		// No expiry date outranks any date; otherwise the later date wins.
		if !ok || (cur.expires != nil && (e == nil || e.After(*cur.expires))) {
			best[t] = held{n, e}
		}
	}
	drows.Close()
	if err := drows.Err(); err != nil {
		return nil, err
	}

	now := today()
	out := make([]ComplianceItem, 0, len(required))
	for _, t := range required {
		h, ok := best[t]
		it := ComplianceItem{DocType: t, Status: "missing"}
		if ok {
			it.Status, it.Number = "ok", h.number
			if h.expires != nil {
				d := int(h.expires.UTC().Sub(now).Hours() / 24)
				day := h.expires.UTC().Format("2006-01-02")
				it.Expires, it.DaysLeft = &day, &d
				if d < 0 {
					it.Status = "expired"
				} else if d <= warnDays {
					it.Status = "expiring"
				}
			}
		}
		out = append(out, it)
	}
	return out, nil
}

// assertSupplierUsable is the one check behind orders, awards and invitations.
//
//   - Suspended for quality: refused, always.
//   - Inactive: refused for an invitation, as before. For an order or award it
//     is refused only in block mode, so turning this on does not by itself stop
//     an order that goes through today.
//   - Missing or expired required documents: refused in block mode, written to
//     the audit log in warn mode.
//
// A supplier that does not exist is the caller's to report for an order (the
// foreign key does), and refused here for an invitation.
func assertSupplierUsable(ctx context.Context, tx pgx.Tx, vendorID string, use supplierUse) error {
	vendorID = strings.TrimSpace(vendorID)
	var name, status, quality string
	err := tx.QueryRow(ctx, `SELECT name, status, quality_status FROM vendors WHERE id::text = $1`, vendorID).Scan(&name, &status, &quality)
	if errors.Is(err, pgx.ErrNoRows) {
		if use == useInvite {
			return fmt.Errorf("%w: invited vendor %s does not exist", ErrInvalidArgument, vendorID)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if quality == "suspended" {
		if use == useInvite {
			return fmt.Errorf("%w: invited vendor %s is suspended for quality", ErrInvalidArgument, vendorID)
		}
		return ErrSupplierSuspended
	}
	mode, err := supplierSetting(ctx, tx, SettingComplianceMode)
	if err != nil {
		return err
	}
	block := mode == "block"
	if s := strings.ToLower(strings.TrimSpace(status)); s != "active" && s != "" {
		if use == useInvite {
			return fmt.Errorf("%w: invited vendor %s is %s, not active", ErrInvalidArgument, vendorID, status)
		}
		if block {
			return fmt.Errorf("%w: supplier %s is %s, so it cannot take new orders", ErrConflict, name, status)
		}
	}

	items, err := supplierComplianceItems(ctx, tx, vendorID)
	if err != nil {
		return err
	}
	var stops, notes []string
	for _, it := range items {
		switch {
		case it.blocks():
			stops = append(stops, it.words())
		case it.Status == "expiring":
			notes = append(notes, it.words())
		}
	}
	if len(stops) > 0 && block {
		what := map[supplierUse]string{useOrder: "take new orders", useAward: "be awarded a tender", useInvite: "be invited to a tender"}[use]
		return fmt.Errorf("%w: supplier %s cannot %s: %s", ErrConflict, name, what, strings.Join(stops, "; "))
	}
	if all := append(stops, notes...); len(all) > 0 {
		_, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ('system','compliance-warning',$1,$2)`,
			vendorID, "supplier documents: "+strings.Join(all, "; "))
		return err
	}
	return nil
}

// assertInvitable requires every invited supplier to be usable for a tender.
func assertInvitable(ctx context.Context, tx pgx.Tx, ids []string) error {
	for _, id := range ids {
		if err := assertSupplierUsable(ctx, tx, id, useInvite); err != nil {
			return err
		}
	}
	return nil
}

// --- tax fields -----------------------------------------------------------

// VendorCompliance is a supplier's tax identity and document standing.
type VendorCompliance struct {
	VendorID          string           `json:"vendorId"`
	Name              string           `json:"name"`
	LegalName         string           `json:"legalName"`
	TIN               string           `json:"tin"`
	VATRegistered     bool             `json:"vatRegistered"`
	WithholdingExempt bool             `json:"withholdingExempt"`
	Mode              string           `json:"mode"`
	Items             []ComplianceItem `json:"requirements"`
	BlocksNewWork     bool             `json:"blocksNewWork"`
	Documents         []SupplierDoc    `json:"documents"`
}

// SupplierDoc is one document on file.
type SupplierDoc struct {
	ID        string  `json:"id"`
	DocType   string  `json:"docType"`
	Number    string  `json:"number"`
	IssuedOn  *string `json:"issuedOn,omitempty"`
	ExpiresOn *string `json:"expiresOn,omitempty"`
	FileRef   string  `json:"fileRef"`
	CheckedBy string  `json:"checkedBy,omitempty"`
	CheckedAt *string `json:"checkedAt,omitempty"`
	CreatedBy string  `json:"createdBy"`
}

const supplierDocCols = `id::text, doc_type, number, to_char(issued_on,'YYYY-MM-DD'), to_char(expires_on,'YYYY-MM-DD'), file_ref,
	checked_by, to_char(checked_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'), created_by`

func scanSupplierDoc(r pgx.Row) (SupplierDoc, error) {
	var d SupplierDoc
	err := r.Scan(&d.ID, &d.DocType, &d.Number, &d.IssuedOn, &d.ExpiresOn, &d.FileRef, &d.CheckedBy, &d.CheckedAt, &d.CreatedBy)
	return d, err
}

// GetVendorCompliance shows where a supplier stands.
func (p *Procurement) GetVendorCompliance(ctx context.Context, vendorID string) (*VendorCompliance, error) {
	vendorID = strings.TrimSpace(vendorID)
	out := VendorCompliance{VendorID: vendorID}
	err := p.pool.QueryRow(ctx, `SELECT name, legal_name, tin, vat_registered, withholding_exempt FROM vendors WHERE id::text = $1`, vendorID).
		Scan(&out.Name, &out.LegalName, &out.TIN, &out.VATRegistered, &out.WithholdingExempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if out.Mode, err = supplierSetting(ctx, p.pool, SettingComplianceMode); err != nil {
		return nil, err
	}
	if out.Items, err = supplierComplianceItems(ctx, p.pool, vendorID); err != nil {
		return nil, err
	}
	for _, it := range out.Items {
		out.BlocksNewWork = out.BlocksNewWork || (out.Mode == "block" && it.blocks())
	}
	if out.Documents, err = p.ListSupplierDocuments(ctx, vendorID); err != nil {
		return nil, err
	}
	return &out, nil
}

// VendorTaxChange is a partial update of the tax fields; nil means no change.
// WithholdingExempt is read-only: a different value is refused.
type VendorTaxChange struct {
	LegalName         *string
	TIN               *string
	VATRegistered     *bool
	WithholdingExempt *bool
}

func normTIN(s string) string {
	return strings.ToUpper(strings.Join(strings.Fields(s), ""))
}

// SetVendorTax changes the tax fields and tells the other services. A tax
// number already held by another supplier is refused, naming that supplier.
func (p *Procurement) SetVendorTax(ctx context.Context, vendorID string, ch VendorTaxChange, by string) (*VendorCompliance, error) {
	vendorID = strings.TrimSpace(vendorID)
	if ch.TIN != nil {
		t := normTIN(*ch.TIN)
		ch.TIN = &t
	}
	if ch.LegalName != nil {
		l := strings.TrimSpace(*ch.LegalName)
		ch.LegalName = &l
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if ch.TIN != nil && *ch.TIN != "" {
		var other string
		err := tx.QueryRow(ctx, `SELECT name FROM vendors WHERE upper(regexp_replace(tin,'\s','','g')) = $1 AND id::text <> $2 LIMIT 1`, *ch.TIN, vendorID).Scan(&other)
		if err == nil {
			return nil, fmt.Errorf("%w: tax number %s is already held by supplier %s", ErrConflict, *ch.TIN, other)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	var partyID *string
	var t events.VendorUpsert
	var exempt bool
	err = tx.QueryRow(ctx, `
		UPDATE vendors SET
			legal_name = COALESCE($2, legal_name),
			tin = COALESCE($3, tin),
			vat_registered = COALESCE($4, vat_registered)
		WHERE id::text = $1
		RETURNING party_id::text, name, category, email, phone, country, status, withholding_exempt`,
		vendorID, ch.LegalName, ch.TIN, ch.VATRegistered).
		Scan(&partyID, &t.Name, &t.Category, &t.Email, &t.Phone, &t.Country, &t.Status, &exempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" { // two people added the same number at once
		return nil, fmt.Errorf("%w: that tax number is already held by another supplier", ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	// Finance owns the exemption. The unchanged value is let through: older
	// copies of the app send it with every save.
	if ch.WithholdingExempt != nil && *ch.WithholdingExempt != exempt {
		return nil, fmt.Errorf("%w: Finance sets whether withholding tax applies to a supplier", ErrConflict)
	}
	// The audit line names what changed, not the number itself.
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'update',$2,'supplier tax details changed')`,
		auditName(by), vendorID); err != nil {
		return nil, err
	}
	if partyID != nil {
		t.PartyID, t.Code = *partyID, vendorID
		if err := p.enqueueVendorUpsertedTx(ctx, tx, t); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetVendorCompliance(ctx, vendorID)
}

// VendorMatch is a supplier that looks like the one being added.
type VendorMatch struct {
	ID    string `json:"id"`
	Code  string `json:"code"`
	Name  string `json:"name"`
	Match string `json:"match"` // tin | name
}

// FindVendorDuplicates looks for suppliers with this tax number, then with
// this name (ignoring case and spaces), for the add-supplier form to warn on.
func (p *Procurement) FindVendorDuplicates(ctx context.Context, tin, name string) ([]VendorMatch, error) {
	out := []VendorMatch{}
	if t := normTIN(tin); t != "" {
		rows, err := p.pool.Query(ctx, `SELECT id::text, code, name FROM vendors WHERE upper(regexp_replace(tin,'\s','','g')) = $1`, t)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			m := VendorMatch{Match: "tin"}
			if err := rows.Scan(&m.ID, &m.Code, &m.Name); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, m)
		}
		rows.Close()
	}
	if n := strings.ToLower(strings.Join(strings.Fields(name), "")); n != "" {
		rows, err := p.pool.Query(ctx, `
			SELECT id::text, code, name FROM vendors
			 WHERE lower(regexp_replace(name,'\s','','g')) = $1 OR lower(regexp_replace(legal_name,'\s','','g')) = $1`, n)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			m := VendorMatch{Match: "name"}
			if err := rows.Scan(&m.ID, &m.Code, &m.Name); err != nil {
				rows.Close()
				return nil, err
			}
			dup := false
			for _, o := range out {
				dup = dup || o.ID == m.ID
			}
			if !dup {
				out = append(out, m)
			}
		}
		rows.Close()
	}
	return out, nil
}

// --- documents and requirements ---------------------------------------------

func (p *Procurement) ListSupplierDocuments(ctx context.Context, vendorID string) ([]SupplierDoc, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+supplierDocCols+` FROM supplier_documents WHERE vendor_id::text = $1 ORDER BY doc_type, created_at`, strings.TrimSpace(vendorID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SupplierDoc{}
	for rows.Next() {
		d, err := scanSupplierDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SupplierDocInput is a document to file. Dates are YYYY-MM-DD.
type SupplierDocInput struct {
	DocType   string  `json:"docType"`
	Number    string  `json:"number"`
	IssuedOn  *string `json:"issuedOn"`
	ExpiresOn *string `json:"expiresOn"`
	FileRef   *string `json:"fileRef"`
}

func parseDay(label string, s *string) (*time.Time, error) {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(*s))
	if err != nil {
		return nil, fmt.Errorf("%w: %s must be a date like 2027-03-31", ErrInvalidArgument, label)
	}
	return &t, nil
}

func (p *Procurement) AddSupplierDocument(ctx context.Context, vendorID string, in SupplierDocInput, by string) (*SupplierDoc, error) {
	t := normDocType(in.DocType)
	if t == "" {
		return nil, fmt.Errorf("%w: docType is required", ErrInvalidArgument)
	}
	issued, err := parseDay("issuedOn", in.IssuedOn)
	if err != nil {
		return nil, err
	}
	expires, err := parseDay("expiresOn", in.ExpiresOn)
	if err != nil {
		return nil, err
	}
	if issued != nil && expires != nil && expires.Before(*issued) {
		return nil, fmt.Errorf("%w: the expiry date is before the issue date", ErrInvalidArgument)
	}
	fileRef := ""
	if in.FileRef != nil {
		fileRef = strings.TrimSpace(*in.FileRef)
	}
	d, err := scanSupplierDoc(p.pool.QueryRow(ctx, `
		INSERT INTO supplier_documents (vendor_id, doc_type, number, issued_on, expires_on, file_ref, created_by)
		SELECT id, $2, $3, $4, $5, $6, $7 FROM vendors WHERE id::text = $1
		RETURNING `+supplierDocCols, strings.TrimSpace(vendorID), t, strings.TrimSpace(in.Number), issued, expires, fileRef, auditName(by)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'create',$2,$3)`,
		auditName(by), strings.TrimSpace(vendorID), "supplier document added: "+strings.ReplaceAll(t, "_", " "))
	return &d, err
}

// UpdateSupplierDocument changes a document's number, dates or file. Any change
// clears the "checked" mark: the new details have not been looked at.
func (p *Procurement) UpdateSupplierDocument(ctx context.Context, vendorID, docID string, in SupplierDocInput, by string) (*SupplierDoc, error) {
	issued, err := parseDay("issuedOn", in.IssuedOn)
	if err != nil {
		return nil, err
	}
	expires, err := parseDay("expiresOn", in.ExpiresOn)
	if err != nil {
		return nil, err
	}
	setIssued, setExpires := in.IssuedOn != nil, in.ExpiresOn != nil
	var num, ref *string
	if in.Number != "" {
		n := strings.TrimSpace(in.Number)
		num = &n
	}
	if in.FileRef != nil {
		r := strings.TrimSpace(*in.FileRef)
		ref = &r
	}
	d, err := scanSupplierDoc(p.pool.QueryRow(ctx, `
		UPDATE supplier_documents SET
			number = COALESCE($3, number),
			issued_on = CASE WHEN $4 THEN $5::date ELSE issued_on END,
			expires_on = CASE WHEN $6 THEN $7::date ELSE expires_on END,
			file_ref = COALESCE($8, file_ref),
			checked_by = '', checked_at = NULL
		WHERE id::text = $2 AND vendor_id::text = $1
		RETURNING `+supplierDocCols, strings.TrimSpace(vendorID), strings.TrimSpace(docID), num, setIssued, issued, setExpires, expires, ref))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &d, err
}

// CheckSupplierDocument records who looked at the document and when.
func (p *Procurement) CheckSupplierDocument(ctx context.Context, vendorID, docID, by string) (*SupplierDoc, error) {
	d, err := scanSupplierDoc(p.pool.QueryRow(ctx, `
		UPDATE supplier_documents SET checked_by = $3, checked_at = now()
		WHERE id::text = $2 AND vendor_id::text = $1 RETURNING `+supplierDocCols, strings.TrimSpace(vendorID), strings.TrimSpace(docID), auditName(by)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &d, err
}

func (p *Procurement) DeleteSupplierDocument(ctx context.Context, vendorID, docID, by string) error {
	ct, err := p.pool.Exec(ctx, `DELETE FROM supplier_documents WHERE id::text = $2 AND vendor_id::text = $1`, strings.TrimSpace(vendorID), strings.TrimSpace(docID))
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'delete',$2,'supplier document removed')`, auditName(by), strings.TrimSpace(vendorID))
	return err
}

// DocRequirement says a category of supplier must keep a document type on file;
// a blank category is every supplier.
type DocRequirement struct {
	Category string `json:"category"`
	DocType  string `json:"docType"`
}

func (p *Procurement) ListDocRequirements(ctx context.Context) ([]DocRequirement, error) {
	rows, err := p.pool.Query(ctx, `SELECT category, doc_type FROM supplier_document_requirements ORDER BY category, doc_type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DocRequirement{}
	for rows.Next() {
		var r DocRequirement
		if err := rows.Scan(&r.Category, &r.DocType); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReplaceDocRequirements swaps the whole list.
func (p *Procurement) ReplaceDocRequirements(ctx context.Context, reqs []DocRequirement, by string) ([]DocRequirement, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM supplier_document_requirements`); err != nil {
		return nil, err
	}
	for _, r := range reqs {
		t := normDocType(r.DocType)
		if t == "" {
			return nil, fmt.Errorf("%w: every requirement needs a docType", ErrInvalidArgument)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO supplier_document_requirements (category, doc_type) VALUES ($1,$2) ON CONFLICT DO NOTHING`, strings.TrimSpace(r.Category), t); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'update','supplier-document-requirements','required supplier documents replaced')`, auditName(by)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.ListDocRequirements(ctx)
}
