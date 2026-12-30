package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
)

// UpdateItem applies partial update. preferredVendorID: if non-nil and points to "" => clear.
func (p *Procurement) UpdateItem(
	ctx context.Context,
	id string,
	sku, name, category, uom *string,
	stock, reorder, lastPrice *float64,
	currency *string,
	preferredVendorID *string,
	attrs json.RawMessage,
	auditUser string,
) (*models.Item, error) {
	if uom != nil {
		// A known label is stored as its catalogue code (KGS → kg).
		c := canonicalUnit(*uom)
		uom = &c
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if sku != nil && strings.TrimSpace(*sku) == "" {
		return nil, fmt.Errorf("%w: sku is required", ErrInvalidArgument)
	}
	if name != nil && strings.TrimSpace(*name) == "" {
		return nil, fmt.Errorf("%w: name is required", ErrInvalidArgument)
	}

	var pref interface{}
	if preferredVendorID == nil {
		pref = nil // no change
	} else if strings.TrimSpace(*preferredVendorID) == "" {
		pref = (*string)(nil) // clear
	} else {
		s := strings.TrimSpace(*preferredVendorID)
		pref = s
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	ct, err := tx.Exec(ctx, `
		UPDATE items SET
			sku = COALESCE($2, sku),
			name = COALESCE($3, name),
			category = COALESCE($4, category),
			uom = COALESCE($5, uom),
			stock = COALESCE($6, stock),
			reorder = COALESCE($7, reorder),
			last_price = COALESCE($8, last_price),
			currency = COALESCE($9, currency),
			-- The ELSE branch is cast to uuid, not text: migration 027 retyped
			-- this column, and a CASE whose branches are uuid and text is
			-- rejected outright ("CASE types text and uuid cannot be matched"),
			-- so every PATCH /items failed on a database that had run 027.
			-- NULLIF keeps an empty string meaning "clear" rather than
			-- exploding on an invalid uuid.
			preferred_vendor_id = CASE
				WHEN $10::text IS NULL THEN preferred_vendor_id
				ELSE NULLIF($10::text, '')::uuid
			END,
			-- A patch that names no bag leaves the stored one alone; naming one
			-- replaces it wholesale, because the caller owns its shape and a
			-- merge here would resurrect keys it deliberately removed.
			attrs = COALESCE($11::jsonb, attrs)
		WHERE id = $1`,
		id, sku, name, category, uom, stock, reorder, lastPrice, currency, pref, nullableJSON(attrs),
	)
	if err != nil {
		return nil, err
	}
	if ct.RowsAffected() == 0 {
		return nil, ErrNotFound
	}

	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ($1,$2,$3,$4)`,
		auditUser, "update", id, "item updated",
	); err != nil {
		return nil, err
	}

	var out models.Item
	var prefOut *string
	var rawUnits []byte
	if err := tx.QueryRow(ctx, `
		SELECT id, sku, name, category, uom, stock, reorder, last_price, currency, preferred_vendor_id, attrs,
		       COALESCE(finance_item_id::text, ''), finance_status, over_receipt_pct::float8, units
		FROM items WHERE id = $1`, id,
	).Scan(&out.ID, &out.SKU, &out.Name, &out.Category, &out.UOM, &out.Stock, &out.Reorder, &out.LastPrice, &out.Currency, &prefOut, &out.Attrs,
		&out.FinanceItemID, &out.FinanceStatus, &out.OverReceiptPct, &rawUnits); err != nil {
		return nil, err
	}
	setItemUnits(&out, rawUnits)
	if prefOut != nil {
		out.PreferredVendor = strings.TrimSpace(*prefOut)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *Procurement) DeleteItem(ctx context.Context, id string, auditUser string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Items are shared by SKU: the warehouse holds the same SKU, receipts
	// match lines to it, low-stock alerts raise requisitions by it, and the
	// fuel catalogue (SKUs FUEL-*) is what fleet's fuel requests buy. Only an
	// item never ordered or received can go, and never a fuel catalogue item.
	var sku, category string
	var poLines, grnLines int
	err = tx.QueryRow(ctx, `
		SELECT i.sku, i.category,
		       (SELECT count(*) FROM po_lines WHERE item_id = i.id),
		       (SELECT count(*) FROM grn_lines WHERE item_id = i.id)
		FROM items i WHERE i.id = $1 FOR UPDATE`, id).Scan(&sku, &category, &poLines, &grnLines)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if strings.HasPrefix(strings.ToUpper(sku), "FUEL-") {
		return fmt.Errorf("%w: %s is part of the fuel catalogue that fleet's fuel requests buy; it cannot be deleted", ErrConflict, sku)
	}
	if poLines+grnLines > 0 {
		return fmt.Errorf("%w: item %s is on %d purchase order line(s) and %d goods-received line(s); it cannot be deleted. Keep it, and stop ordering it", ErrConflict, sku, poLines, grnLines)
	}

	ct, err := tx.Exec(ctx, `DELETE FROM items WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "delete", id, "item deleted",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ErrBudgetFromFinance is the refusal for any change to a Finance envelope.
var ErrBudgetFromFinance error = conflictMsg("This budget comes from Finance; change it there.")

// conflictMsg is an ErrConflict whose text is shown to the user as written.
type conflictMsg string

func (e conflictMsg) Error() string        { return string(e) }
func (e conflictMsg) Is(target error) bool { return target == ErrConflict }

// isFinanceBudgetCode reports whether code is a Finance-mirrored envelope.
func isFinanceBudgetCode(code string) bool { return strings.HasPrefix(code, "FIN:") }

// UpdateBudget changes a local envelope. Finance envelopes (code FIN:...) are
// read-only for every field the service stores (code, period, dept, allocated);
// a request that would change one is refused with ErrBudgetFromFinance, and a
// request that repeats the stored values is a no-op. A local envelope cannot be
// set below what is already reserved or spent (ErrUnprocessable). The audit row
// lists every changed field old -> new, and the commitment snapshot is emitted
// so Finance's copy and the threshold alerts follow the edit.
func (p *Procurement) UpdateBudget(ctx context.Context, id string, code, period *string, allocated *float64, dept *string, auditUser string) (*models.Budget, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if code != nil && strings.TrimSpace(*code) == "" {
		return nil, fmt.Errorf("%w: code is required", ErrInvalidArgument)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var old models.Budget
	var oldAlloc, pre, comm, spent decimal.Decimal
	err = tx.QueryRow(ctx, `
		SELECT code, period, COALESCE(dept,''), allocated, pre_committed, committed, spent
		FROM budgets WHERE id = $1 FOR UPDATE`, id,
	).Scan(&old.Code, &old.Period, &old.Dept, &oldAlloc, &pre, &comm, &spent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	var changes []string
	if code != nil && strings.TrimSpace(*code) != old.Code {
		changes = append(changes, fmt.Sprintf("code %s -> %s", old.Code, strings.TrimSpace(*code)))
	}
	if period != nil && *period != old.Period {
		changes = append(changes, fmt.Sprintf("period %s -> %s", old.Period, *period))
	}
	if dept != nil && *dept != old.Dept {
		changes = append(changes, fmt.Sprintf("dept %s -> %s", old.Dept, *dept))
	}
	var allocArg *decimal.Decimal // exact decimal, not a float64 parameter
	if allocated != nil {
		d := money(*allocated)
		if !d.Equal(oldAlloc) {
			changes = append(changes, fmt.Sprintf("allocated %s -> %s", oldAlloc.StringFixed(2), d.StringFixed(2)))
			allocArg = &d
			if d.LessThan(pre.Add(comm).Add(spent)) {
				return nil, fmt.Errorf("%w: allocated %s is below what is already reserved or spent (%s)",
					ErrUnprocessable, d.StringFixed(2), pre.Add(comm).Add(spent).StringFixed(2))
			}
		}
	}
	if isFinanceBudgetCode(old.Code) && len(changes) > 0 {
		return nil, ErrBudgetFromFinance
	}
	if len(changes) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE budgets b SET
				code = COALESCE($2, code),
				period = COALESCE($3, period),
				allocated = COALESCE($4, allocated),
				dept = COALESCE($5, dept),
				remaining = (COALESCE($4, allocated) - pre_committed - committed - spent)
			WHERE id = $1`,
			id, code, period, allocArg, dept,
		); err != nil {
			return nil, err
		}
		if auditUser == "" {
			auditUser = "unknown"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
			auditUser, "update", id, "budget updated: "+strings.Join(changes, "; "),
		); err != nil {
			return nil, err
		}
		if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, id); err != nil {
			return nil, err
		}
	}

	var out models.Budget
	if err := tx.QueryRow(ctx, `
		SELECT id, code, period, allocated, pre_committed, committed, spent, remaining, COALESCE(dept,'') FROM budgets WHERE id = $1`, id,
	).Scan(&out.ID, &out.Code, &out.Period, &out.Allocated, &out.PreCommitted, &out.Committed, &out.Spent, &out.Remaining, &out.Dept); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *Procurement) DeleteBudget(ctx context.Context, id string, auditUser string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var code string
	if err := tx.QueryRow(ctx, `SELECT code FROM budgets WHERE id = $1 FOR UPDATE`, id).Scan(&code); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if isFinanceBudgetCode(code) {
		return ErrBudgetFromFinance
	}
	if _, err := tx.Exec(ctx, `DELETE FROM budgets WHERE id = $1`, id); err != nil {
		return err
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "delete", id, "budget deleted: "+code,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UpdateRfq supports replacing invited list. dueDate: if present and nil => clear. winnerVendorID: if non-nil and points to "" => clear.
// requisitionID: if non-nil and points to "" => clear.
// UpdateRfq patches an RFQ. A requisition change must name an approved one
// (it cannot be cleared); a changed invite list is checked like on create.
// Lines and sealing are fixed once any quote has been recorded (409).
func (p *Procurement) UpdateRfq(
	ctx context.Context,
	id string,
	title, status *string,
	dueDate **time.Time,
	winnerVendorID *string,
	invitedVendorIDs *[]string,
	requisitionID *string,
	lines *[]RfqLineInput,
	sealed *bool,
	auditUser string,
) (*models.Rfq, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if title != nil && strings.TrimSpace(*title) == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidArgument)
	}
	if status != nil && strings.EqualFold(strings.TrimSpace(*status), "awarded") {
		return nil, fmt.Errorf("%w: use POST /rfqs/:id/award", ErrInvalidArgument)
	}

	// Absent = leave alone, present-and-nil = clear, present = set. A single
	// nullable parameter cannot carry all three (leave-alone and clear both
	// arrive as SQL NULL), so the clear travels as an explicit flag.
	setDueArg := dueDate != nil
	var dueArg interface{}
	if dueDate != nil && *dueDate != nil {
		dueArg = **dueDate
	} else {
		dueArg = (*time.Time)(nil)
	}
	var winnerArg interface{}
	if winnerVendorID == nil {
		winnerArg = nil // no change
	} else if strings.TrimSpace(*winnerVendorID) == "" {
		winnerArg = (*string)(nil) // clear
	} else {
		w := strings.TrimSpace(*winnerVendorID)
		winnerArg = w
	}
	var invitedArg interface{}
	if invitedVendorIDs == nil {
		invitedArg = nil // no change
	} else {
		invitedArg = *invitedVendorIDs
	}
	var reqArg interface{}
	if requisitionID != nil {
		reqArg = strings.TrimSpace(*requisitionID)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	st, err := loadRfqState(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if dueDate != nil {
		var next *time.Time
		if *dueDate != nil {
			next = *dueDate
		}
		if err := p.rfqDueChange(ctx, tx, st, next, auditUser); err != nil {
			return nil, err
		}
	}
	if requisitionID != nil && strings.TrimSpace(*requisitionID) != deref(st.requisitionID) {
		if err := assertRfqRequisition(ctx, tx, *requisitionID); err != nil {
			return nil, err
		}
	}
	if invitedVendorIDs != nil {
		if err := assertInvitable(ctx, tx, *invitedVendorIDs); err != nil {
			return nil, err
		}
	}
	if lines != nil || (sealed != nil && *sealed != st.sealed) {
		has, err := rfqHasQuotes(ctx, tx, st.id)
		if err != nil {
			return nil, err
		}
		if has {
			return nil, fmt.Errorf("%w: RFQ already has quotes; its lines and sealing can no longer change", ErrConflict)
		}
	}

	ct, err := tx.Exec(ctx, `
		UPDATE rfqs SET
			title = COALESCE($2, title),
			status = COALESCE($3, status),
			due_date = CASE WHEN $8::bool THEN $4::date ELSE due_date END,
			winner_vendor_id = CASE WHEN $5::text IS NULL THEN winner_vendor_id ELSE NULLIF($5::text, '')::uuid END,
			invited_vendor_ids = CASE WHEN $6::uuid[] IS NULL THEN invited_vendor_ids ELSE $6::uuid[] END,
			requisition_id = CASE WHEN $7::text IS NULL THEN requisition_id ELSE NULLIF($7::text, '')::uuid END,
			sealed = COALESCE($9, sealed)
		WHERE id::text = $1`,
		st.id, title, status, dueArg, winnerArg, invitedArg, reqArg, setDueArg, sealed,
	)
	if err != nil {
		return nil, err
	}
	if ct.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	if lines != nil {
		reqID := deref(st.requisitionID)
		if requisitionID != nil {
			reqID = strings.TrimSpace(*requisitionID)
		}
		if err := replaceRfqLines(ctx, tx, st.id, *lines, reqID); err != nil {
			return nil, err
		}
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "update", id, "rfq updated",
	); err != nil {
		return nil, err
	}
	if err := p.queueTenderChanges(ctx, tx, st, invitedVendorIDs, setDueArg, auditUser); err != nil {
		return nil, err
	}
	out, err := readRfq(ctx, tx, st.id)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *Procurement) DeleteRfq(ctx context.Context, id string, auditUser string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	ct, err := tx.Exec(ctx, `DELETE FROM rfqs WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "delete", id, "rfq deleted",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UpdateContract start/end: if present and nil => clear.
func (p *Procurement) UpdateContract(
	ctx context.Context,
	id string,
	vendorID, title *string,
	startDate, endDate **time.Time,
	value *float64,
	currency, status *string,
	committedVolume *float64,
	notes *string,
	auditUser string,
) (*models.Contract, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if vendorID != nil && strings.TrimSpace(*vendorID) == "" {
		return nil, fmt.Errorf("%w: vendorId is required", ErrInvalidArgument)
	}
	if title != nil && strings.TrimSpace(*title) == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidArgument)
	}
	// Absent = leave alone, present-and-nil = clear, present = set. A single
	// nullable parameter cannot carry all three (leave-alone and clear both
	// arrive as SQL NULL), so the clear travels as an explicit flag.
	setSdArg := startDate != nil
	var sdArg interface{}
	if startDate != nil && *startDate != nil {
		sdArg = **startDate
	} else {
		sdArg = (*time.Time)(nil)
	}
	// Absent = leave alone, present-and-nil = clear, present = set. A single
	// nullable parameter cannot carry all three (leave-alone and clear both
	// arrive as SQL NULL), so the clear travels as an explicit flag.
	setEdArg := endDate != nil
	var edArg interface{}
	if endDate != nil && *endDate != nil {
		edArg = **endDate
	} else {
		edArg = (*time.Time)(nil)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// A copy of a Contract Management contract keeps that service's terms:
	// only its supplier, notes and committed volume are procurement's.
	source, err := contractSource(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if source == SourceContractManagement {
		// Clients save the whole record back, so the terms arrive unchanged
		// on every edit; only a real change to one is refused.
		changed, err := cmTermsChanged(ctx, tx, id, title, startDate, endDate, value, currency, status)
		if err != nil {
			return nil, err
		}
		if changed {
			return nil, ErrContractOwnedByCM
		}
		title, startDate, endDate, value, currency, status = nil, nil, nil, nil, nil, nil
	}

	ct, err := tx.Exec(ctx, `
		UPDATE contracts SET
			vendor_id = COALESCE($2, vendor_id),
			title = COALESCE($3, title),
			start_date = CASE WHEN $10::bool THEN $4::date ELSE start_date END,
			end_date = CASE WHEN $11::bool THEN $5::date ELSE end_date END,
			value = COALESCE($6, value),
			currency = COALESCE($7, currency),
			status = COALESCE($8, status),
			committed_volume = COALESCE($9, committed_volume),
			notes = COALESCE($12, notes)
		WHERE id = $1`,
		id, vendorID, title, sdArg, edArg, value, currency, status, committedVolume, setSdArg, setEdArg, trimPtr(notes),
	)
	if err != nil {
		return nil, err
	}
	if ct.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "update", id, "contract updated",
	); err != nil {
		return nil, err
	}

	var out models.Contract
	var sd, ed *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT id, COALESCE(doc_no, ''), COALESCE(vendor_id::text, ''), title, start_date, end_date, value, currency, status, committed_volume, notes
		FROM contracts WHERE id = $1`, id,
	).Scan(&out.ID, &out.DocNo, &out.VendorID, &out.Title, &sd, &ed, &out.Value, &out.Currency, &out.Status, &out.CommittedVolume, &out.Notes); err != nil {
		return nil, err
	}
	if sd != nil {
		out.StartDate = sd.UTC().Format("2006-01-02")
	}
	if ed != nil {
		out.EndDate = ed.UTC().Format("2006-01-02")
	}
	if err := attachContractLinks(ctx, tx, []*models.Contract{&out}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *Procurement) DeleteContract(ctx context.Context, id string, auditUser string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	source, err := contractSource(ctx, tx, id)
	if err != nil {
		return err
	}
	if source == SourceContractManagement {
		return ErrContractOwnedByCM
	}
	ct, err := tx.Exec(ctx, `DELETE FROM contracts WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "delete", id, "contract deleted",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UpdateInvoice supports clearing invoiceNo, poId, invoiceDate, dueDate by passing pointers to "" (handlers do this).
// matchStatus is derived by the service on create/approve; the HTTP handler
// always passes nil, and the parameter remains only for internal callers.
// InvoiceTaxPatch is the PATCH form of InvoiceTax: nil leaves a field alone.
type InvoiceTaxPatch struct {
	Quantity  *float64
	VatAmount *float64
	TaxCode   *string
	// EfrisNumber: nil leaves it alone, "" clears it.
	EfrisNumber *string
}

// UpdateInvoice patches an invoice that has not been approved. An approved
// (or paid) invoice has been booked in finance and is locked: 409, and a
// credit or debit note is the correction. Status cannot be set to Approved or
// a payment status here (POST /invoices/:id/approve and finance's payment
// writeback own those), and matchStatus is computed: any value sent is
// replaced by the recomputed three-way match.
func (p *Procurement) UpdateInvoice(
	ctx context.Context,
	id string,
	invoiceNo, vendorID, poID *string,
	amount *float64,
	currency, status, matchStatus *string,
	invoiceDate **time.Time,
	varianceResolution *string,
	dueDate **time.Time,
	tax InvoiceTaxPatch,
	auditUser string,
) (*models.Invoice, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if vendorID != nil && strings.TrimSpace(*vendorID) == "" {
		return nil, fmt.Errorf("%w: vendorId is required", ErrInvalidArgument)
	}
	_ = matchStatus // computed; see doc comment
	if status != nil {
		switch strings.ToLower(strings.TrimSpace(*status)) {
		case "approved":
			return nil, fmt.Errorf("%w: use POST /invoices/:id/approve", ErrInvalidArgument)
		case "paid", "part paid", "partially paid":
			return nil, fmt.Errorf("%w: payment status comes from finance", ErrInvalidArgument)
		case strings.ToLower(SupplierSubmittedStatus):
			return nil, fmt.Errorf("%w: only the supplier portal submits invoices in that status", ErrInvalidArgument)
		}
	}
	if currency != nil {
		c := currencyOrBase(*currency)
		currency = &c
	}

	var invNoArg interface{}
	if invoiceNo == nil {
		invNoArg = nil
	} else if strings.TrimSpace(*invoiceNo) == "" {
		invNoArg = (*string)(nil)
	} else {
		s := strings.TrimSpace(*invoiceNo)
		invNoArg = s
	}
	var poArg interface{}
	if poID == nil {
		poArg = nil
	} else if strings.TrimSpace(*poID) == "" {
		poArg = (*string)(nil)
	} else {
		s := strings.TrimSpace(*poID)
		poArg = s
	}
	// Absent = leave alone, present-and-nil = clear, present = set. A single
	// nullable parameter cannot carry all three (leave-alone and clear both
	// arrive as SQL NULL), so the clear travels as an explicit flag.
	setDateArg := invoiceDate != nil
	var dateArg interface{}
	if invoiceDate != nil && *invoiceDate != nil {
		dateArg = **invoiceDate
	} else {
		dateArg = (*time.Time)(nil)
	}
	setDue := dueDate != nil
	var dueArg interface{}
	if dueDate != nil && *dueDate != nil {
		dueArg = **dueDate
	} else {
		dueArg = (*time.Time)(nil)
	}
	var resolutionArg *string
	if varianceResolution != nil {
		s := strings.TrimSpace(*varianceResolution)
		resolutionArg = &s
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var curStatus, curVendor, curNo string
	var curAmount, curVat float64
	var curQty *float64
	if err := tx.QueryRow(ctx, `SELECT status, amount, vat_amount, quantity, vendor_id::text, COALESCE(invoice_no, '') FROM invoices WHERE id::text = $1 FOR UPDATE`, id).
		Scan(&curStatus, &curAmount, &curVat, &curQty, &curVendor, &curNo); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if invoiceBooked(curStatus) {
		return nil, fmt.Errorf("%w: invoice is %s and booked in finance; correct it with a credit or debit note", ErrConflict, curStatus)
	}
	// The supplier's own document: accept it (then edit) or reject it.
	if strings.EqualFold(strings.TrimSpace(curStatus), SupplierSubmittedStatus) {
		return nil, fmt.Errorf("%w: accept or reject the supplier's invoice before changing it", ErrConflict)
	}
	nextAmount, nextVat, nextQty := curAmount, curVat, curQty
	if amount != nil {
		nextAmount = *amount
	}
	if tax.VatAmount != nil {
		nextVat = *tax.VatAmount
	}
	if tax.Quantity != nil {
		nextQty = tax.Quantity
	}
	if err := validateInvoiceTax(nextAmount, nextVat, nextQty); err != nil {
		return nil, err
	}
	// Check the number when it, or the supplier, changes, or when a rejected
	// invoice is reopened. Other edits to an invoice that is already a copy
	// still go through, so it can be corrected.
	nextVendor, nextNo, nextStatus := curVendor, curNo, curStatus
	if vendorID != nil {
		nextVendor = strings.TrimSpace(*vendorID)
	}
	if invoiceNo != nil && strings.TrimSpace(*invoiceNo) != "" {
		nextNo = strings.TrimSpace(*invoiceNo)
	}
	if status != nil {
		nextStatus = *status
	}
	if !invoiceClosed(nextStatus) && (!strings.EqualFold(nextVendor, curVendor) || nextNo != strings.TrimSpace(curNo) || invoiceClosed(curStatus)) {
		if err := assertInvoiceNoFree(ctx, tx, nextVendor, nextNo, id); err != nil {
			return nil, err
		}
	}
	var taxCodeArg *string
	if tax.TaxCode != nil {
		s := strings.TrimSpace(*tax.TaxCode)
		taxCodeArg = &s
	}

	ct, err := tx.Exec(ctx, `
		UPDATE invoices SET
			invoice_no = CASE WHEN $2::text IS NULL THEN invoice_no ELSE $2::text END,
			vendor_id = COALESCE($3, vendor_id),
			po_id = CASE WHEN $4::text IS NULL THEN po_id ELSE NULLIF($4::text, '')::uuid END,
			amount = COALESCE($5, amount),
			currency = COALESCE($6, currency),
			status = COALESCE($7, status),
			invoice_date = CASE WHEN $12::bool THEN $8::date ELSE invoice_date END,
			variance_resolution = COALESCE($9, variance_resolution),
			due_date = CASE WHEN $11::bool THEN $10::date ELSE due_date END,
			quantity = COALESCE($13, quantity),
			vat_amount = COALESCE($14, vat_amount),
			tax_code = COALESCE($15, tax_code),
			efris_number = COALESCE($16, efris_number)
		WHERE id::text = $1`,
		id, invNoArg, vendorID, poArg, amount, currency, status, dateArg, resolutionArg, dueArg, setDue, setDateArg,
		tax.Quantity, tax.VatAmount, taxCodeArg, trimPtr(tax.EfrisNumber),
	)
	if err != nil {
		return nil, err
	}
	if ct.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	if poID != nil {
		// A changed PO link drops the old receipt reference; the match below
		// finds the new one.
		if _, err := tx.Exec(ctx, `UPDATE invoices SET grn_id = NULL WHERE id::text = $1`, id); err != nil {
			return nil, err
		}
	}
	if _, err := p.rematchInvoice(ctx, tx, id); err != nil {
		return nil, err
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "update", id, "invoice updated",
	); err != nil {
		return nil, err
	}

	out, err := scanInvoice(tx.QueryRow(ctx, `SELECT `+invoiceSelectCols+` FROM invoices WHERE id::text = $1`, id))
	if err != nil {
		return nil, err
	}
	if out.PossibleDuplicateOf, err = possibleDuplicates(ctx, tx, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteInvoice removes an invoice that has not been booked in finance.
// Approved or paid invoices return 409: finance holds an AP item for them.
func (p *Procurement) DeleteInvoice(ctx context.Context, id string, auditUser string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM invoices WHERE id::text = $1 FOR UPDATE`, id).Scan(&status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if invoiceBooked(status) {
		return fmt.Errorf("%w: invoice is %s and booked in finance; it cannot be deleted", ErrConflict, status)
	}
	ct, err := tx.Exec(ctx, `DELETE FROM invoices WHERE id::text = $1`, id)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "delete", id, "invoice deleted",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// syncPOLines makes a PO's lines equal to next by editing them in place:
// each incoming line updates the first unused existing line for the same item
// (keeping its id and received_qty), unmatched incoming lines are inserted, and
// existing lines left over are deleted. A line that has received anything is
// never deleted (the caller already refuses line edits after a receipt; this
// is the backstop).
func syncPOLines(ctx context.Context, tx pgx.Tx, poID string, next []models.PoLine) error {
	type cur struct {
		id       int64
		itemID   string
		service  string
		received float64
		used     bool
	}
	rows, err := tx.Query(ctx, `SELECT id, COALESCE(item_id::text, ''), description, received_qty FROM po_lines WHERE po_id = $1 ORDER BY id`, poID)
	if err != nil {
		return err
	}
	var existing []*cur
	for rows.Next() {
		c := &cur{}
		if err := rows.Scan(&c.id, &c.itemID, &c.service, &c.received); err != nil {
			rows.Close()
			return err
		}
		existing = append(existing, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, ln := range next {
		var match *cur
		for _, c := range existing {
			if !c.used && c.itemID == ln.ItemID && c.service == ln.Description {
				match = c
				break
			}
		}
		if match != nil {
			match.used = true
			s, err := poLineUnits(ctx, tx, ln)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE po_lines SET qty = $2, unit_price = $3, uom = $4, work_order_num = $5,
				       entered_qty = $6, entered_uom = $7, uom_factor = $8, entered_unit_price = $9
				WHERE id = $1`,
				match.id, s.qty, s.price, s.uom, ln.WorkOrderNum, s.enteredQty, s.enteredUOM, s.factor, s.enteredPrice); err != nil {
				return err
			}
			continue
		}
		if err := insertPOLine(ctx, tx, poID, ln); err != nil {
			return err
		}
	}
	for _, c := range existing {
		if c.used {
			continue
		}
		if c.received > 0 {
			return fmt.Errorf("%w: a received purchase-order line cannot be removed", ErrConflict)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM po_lines WHERE id = $1`, c.id); err != nil {
			return err
		}
	}
	return nil
}

// loadPOLines reads a PO's lines with their running received quantity.
func loadPOLines(ctx context.Context, q querier, poID string) ([]models.PoLine, error) {
	rows, err := q.Query(ctx, `SELECT id, COALESCE(item_id::text, ''), description, uom, work_order_num, qty, unit_price, received_qty,
	       entered_qty, entered_uom, uom_factor, entered_unit_price FROM po_lines WHERE po_id::text = $1 ORDER BY id`, poID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.PoLine{}
	for rows.Next() {
		var ln models.PoLine
		if err := rows.Scan(&ln.ID, &ln.ItemID, &ln.Description, &ln.UOM, &ln.WorkOrderNum, &ln.Qty, &ln.Price, &ln.ReceivedQty,
			&ln.EnteredQty, &ln.EnteredUOM, &ln.UOMFactor, &ln.EnteredPrice); err != nil {
			return nil, err
		}
		out = append(out, ln)
	}
	return out, rows.Err()
}

// UpdatePurchaseOrder supports replacing lines. expectedDate: if present and nil => clear.
// requisitionID: if non-nil and points to "" => clear.
func (p *Procurement) UpdatePurchaseOrder(
	ctx context.Context,
	id string,
	vendorID, title, currency, status *string,
	expectedDate **time.Time,
	budgetID *string,
	lines *[]models.PoLine,
	requisitionID *string,
	auditUser string,
	paymentTerms ...POPaymentTerms,
) (*models.Po, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if vendorID != nil && strings.TrimSpace(*vendorID) == "" {
		return nil, fmt.Errorf("%w: vendorId is required", ErrInvalidArgument)
	}
	if title != nil && strings.TrimSpace(*title) == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidArgument)
	}
	if budgetID != nil && strings.TrimSpace(*budgetID) == "" {
		return nil, fmt.Errorf("%w: budgetId cannot be blank", ErrInvalidArgument)
	}
	if lines != nil && len(*lines) == 0 {
		return nil, fmt.Errorf("%w: at least one line item is required", ErrInvalidArgument)
	}

	// Absent = leave alone, present-and-nil = clear, present = set. A single
	// nullable parameter cannot carry all three (leave-alone and clear both
	// arrive as SQL NULL), so the clear travels as an explicit flag.
	setExArg := expectedDate != nil
	var exArg interface{}
	if expectedDate != nil && *expectedDate != nil {
		exArg = **expectedDate
	} else {
		exArg = (*time.Time)(nil)
	}
	var reqArg interface{}
	if requisitionID != nil {
		s := strings.TrimSpace(*requisitionID)
		reqArg = s // empty clears (NULLIF below)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// Load current vendor id (to adjust open_pos if vendor changes), the creator
	// (segregation-of-duties), and the firm-encumbrance state (to keep committed
	// in sync on edit/reject). Lock the PO row to serialize with GRN-posting.
	var curVendor, createdBy, curStatus, poBudgetID, curCurrency, curTerms, curContract, curReq, curAddress string
	var curTotal, spentRecognized float64
	var budgetCommitted bool
	if err := tx.QueryRow(ctx, `
		SELECT vendor_id, COALESCE(created_by, ''), status, COALESCE(budget_id::text, ''), total, spent_recognized, budget_committed,
		       COALESCE(currency, ''), COALESCE(payment_terms, ''), COALESCE(contract_id::text, ''), COALESCE(requisition_id::text, ''), delivery_address
		FROM purchase_orders WHERE id = $1 FOR UPDATE`, id,
	).Scan(&curVendor, &createdBy, &curStatus, &poBudgetID, &curTotal, &spentRecognized, &budgetCommitted,
		&curCurrency, &curTerms, &curContract, &curReq, &curAddress); err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}

	// Status: a PATCH may only make the manual moves in poManualTransitions.
	// Approved/Rejected come from POST /purchase-orders/:id/approve|reject and
	// receipt statuses are computed, so setting them returns 400. Re-sending
	// the current status is not a change.
	_ = createdBy // segregation of duties now lives in ApprovePurchaseOrder
	curLower := strings.ToLower(strings.TrimSpace(curStatus))
	if status != nil {
		next := strings.ToLower(strings.TrimSpace(*status))
		if next == curLower {
			status = nil
		} else {
			if poComputedStatuses[next] {
				return nil, ErrPOStatusViaActions
			}
			if !poManualTransitions[curLower][next] {
				return nil, fmt.Errorf("%w: a purchase order cannot move from %s to %s", ErrConflict, curStatus, strings.TrimSpace(*status))
			}
			canon := map[string]string{"draft": "Draft", "pending approval": "Pending Approval", "cancelled": "Cancelled"}[next]
			status = &canon
		}
	}
	var anyReceived bool
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(BOOL_OR(received_qty > 0), FALSE) OR $2 > 0 FROM po_lines WHERE po_id = $1`, id, spentRecognized,
	).Scan(&anyReceived); err != nil {
		return nil, err
	}
	if lines != nil && anyReceived {
		return nil, fmt.Errorf("%w: purchase order has receipts; its lines can no longer be edited", ErrConflict)
	}
	if status != nil && *status == "Cancelled" && anyReceived {
		return nil, fmt.Errorf("%w: purchase order has receipts and cannot be cancelled", ErrConflict)
	}

	// What the approvers signed for: supplier, currency, budget, lines and
	// payment terms. A PATCH usually re-sends every field, so each is compared
	// with the stored value; only a real difference counts.
	change := poChange{}
	newVendor := curVendor
	if vendorID != nil {
		v := strings.TrimSpace(*vendorID)
		newVendor, vendorID = v, &v
		change.vendor = !strings.EqualFold(v, curVendor)
	}
	newCurrency := curCurrency
	if currency != nil {
		if strings.TrimSpace(*currency) == "" {
			currency = nil // blank = leave alone
		} else {
			c := currencyOrBase(*currency)
			newCurrency, currency = c, &c
			change.currency = c != currencyOrBase(curCurrency)
		}
	}
	newBudget := poBudgetID
	if budgetID != nil {
		b := strings.TrimSpace(*budgetID)
		newBudget, budgetID = b, &b
		change.budget = !strings.EqualFold(b, poBudgetID)
	}
	if t := firstTerms(paymentTerms); t.Terms != nil {
		// Recording terms an order never had is filling in a blank; replacing
		// agreed terms is a change the approvers have not seen.
		change.newTerms = strings.TrimSpace(*t.Terms)
		change.terms = strings.TrimSpace(curTerms) != "" && change.newTerms != strings.TrimSpace(curTerms)
	}
	if a := firstTerms(paymentTerms).Delivery.Address; a != nil {
		// As with terms: naming an address is filling in a blank, sending the
		// goods somewhere else is for the approvers.
		next, err := cleanText("the delivery address", *a, 500, false)
		if err != nil {
			return nil, err
		}
		change.oldAddress, change.newAddress = curAddress, next
		change.delivery = curAddress != "" && next != curAddress
	}
	if anyReceived && (change.vendor || change.currency || change.budget) {
		return nil, fmt.Errorf("%w: purchase order has receipts; its supplier, currency and budget can no longer be changed", ErrConflict)
	}

	// Once goods have arrived an order is not sent back for approval, so what
	// the approvers agreed cannot be replaced any more. Blanks can be filled in.
	if poIssued[curLower] && curLower != "approved" && (change.terms || change.delivery) {
		return nil, fmt.Errorf("%w: purchase order has receipts; its agreed payment terms and delivery address can no longer be changed", ErrConflict)
	}

	// If lines are provided, replace and recompute total.
	var priorLines []models.PoLine
	var totalPtr *float64
	if lines != nil {
		cur, err := loadPOLines(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		next := append([]models.PoLine(nil), *lines...)
		priorLines = cur
		var total float64
		for i := range next {
			if err := checkPOLine(&next[i]); err != nil {
				return nil, err
			}
			total += next[i].Qty * next[i].Price
		}
		lines = &next
		change.lines = !samePOLines(cur, next)
		totalPtr = &total
		if err := syncPOLines(ctx, tx, id, *lines); err != nil {
			return nil, err
		}
	}

	nextStatus, newTotal := curLower, curTotal
	if status != nil {
		nextStatus = strings.ToLower(strings.TrimSpace(*status))
	}
	if totalPtr != nil {
		newTotal = *totalPtr
	}
	change.total = floatChanged(totalPtr, curTotal)
	detail, err := change.describe(ctx, tx, curVendor, newVendor, curCurrency, newCurrency, poBudgetID, newBudget, curTerms, curTotal, newTotal)
	if err != nil {
		return nil, err
	}

	// A new currency or budget moves the whole commitment: give the old
	// envelope back exactly what was booked (at the frozen rate, so before the
	// row changes), then book afresh below. Nothing is received yet here.
	moved := change.currency || change.budget
	// A draft reserves nothing: going back to Draft gives back the open
	// commitment and the requisition's pre-commit it had converted.
	toDraft := nextStatus == "draft" && curLower != "draft"
	effReq := curReq
	if s, ok := reqArg.(string); ok {
		effReq = s
	}
	if toDraft && budgetCommitted {
		if err := p.releasePOReservation(ctx, tx, id, poBudgetID, curReq, money(curTotal), money(spentRecognized)); err != nil {
			return nil, err
		}
		budgetCommitted = false
		detail += "; returned to draft, budget released"
	} else if moved && budgetCommitted {
		if err := p.releasePOEncumbrance(ctx, tx, id, poBudgetID, money(curTotal), money(spentRecognized)); err != nil {
			return nil, err
		}
		budgetCommitted = false
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET budget_committed = FALSE WHERE id = $1`, id); err != nil {
			return nil, err
		}
	}

	if s, ok := reqArg.(string); ok && s != "" && !strings.EqualFold(s, curReq) {
		if err := lockRequisition(ctx, tx, s); err != nil { // before the foreign key takes its share lock
			return nil, err
		}
	}
	ct, err := tx.Exec(ctx, `
		UPDATE purchase_orders SET
			vendor_id = COALESCE($2, vendor_id),
			title = COALESCE($3, title),
			total = COALESCE($4, total),
			currency = COALESCE($5, currency),
			status = COALESCE($6, status),
			expected_date = CASE WHEN $10::bool THEN $7::date ELSE expected_date END,
			budget_id = COALESCE($8, budget_id),
			requisition_id = CASE WHEN $9::text IS NULL THEN requisition_id ELSE NULLIF($9::text, '')::uuid END
		WHERE id = $1`,
		id, vendorID, title, totalPtr, currency, status, exArg, budgetID, reqArg, setExArg,
	)
	if err != nil {
		return nil, err
	}
	if ct.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	if change.currency {
		// The frozen rate belonged to the old currency.
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET fx_rate_to_base = 1, fx_rate_stamped_at = NULL WHERE id = $1`, id); err != nil {
			return nil, err
		}
	}
	if err := applyPOPaymentTerms(ctx, tx, id, firstTerms(paymentTerms)); err != nil {
		return nil, err
	}
	// An order on a contract is held to its limits for what the edit adds.
	var editWarnings []string
	if curContract != "" {
		w, err := p.checkContractOnEdit(ctx, tx, id, curContract, curLower, nextStatus, change, curTotal, newTotal, curCurrency, newCurrency, priorLines, auditUser)
		if err != nil {
			return nil, err
		}
		editWarnings = append(editWarnings, w...)
	}

	w, err := p.checkRequisitionOnEdit(ctx, tx, id, curReq, reqArg, curLower, nextStatus, curTotal, newTotal, curCurrency, newCurrency, auditUser)
	if err != nil {
		return nil, err
	}
	editWarnings = append(editWarnings, w...)

	// Adjust vendor open_pos if vendor changed — and refuse moving an order
	// to a supplier procurement has suspended for quality.
	if change.vendor {
		// The old supplier's answer to the order is not the new one's.
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET ack_status = '', ack_note = '', ack_at = NULL, ack_by = '' WHERE id = $1`, id); err != nil {
			return nil, err
		}
		if err := assertSupplierUsable(ctx, tx, newVendor, useOrder); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = GREATEST(open_pos - 1, 0) WHERE id = $1`, curVendor); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = open_pos + 1 WHERE id = $1`, newVendor); err != nil {
			return nil, err
		}
	}

	// A change to anything the approvers signed for sends an approved (or
	// part-signed) PO back for approval with its signatures cleared; so does a
	// resubmission.
	if change.material() || nextStatus == "pending approval" && status != nil {
		if err := voidPOSignatures(ctx, tx, id); err != nil {
			return nil, err
		}
		if curLower == "approved" && nextStatus != "cancelled" {
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = 'Pending Approval' WHERE id = $1`, id); err != nil {
				return nil, err
			}
			detail += "; sent back for approval"
			// The supplier answered the old version. They answer the new one afresh.
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET ack_status = '', ack_note = '', ack_at = NULL, ack_by = '' WHERE id = $1`, id); err != nil {
				return nil, err
			}
		}
	}
	// Book the commitment afresh on the new currency or budget, or again when a
	// rejected/released PO is resubmitted. A rejected or cancelled PO holds none.
	// A Draft holds nothing; the order reserves (consuming the requisition's
	// pre-commit, under the hard ceiling) when it leaves Draft.
	live := nextStatus != "rejected" && nextStatus != "cancelled" && nextStatus != "draft"
	resubmitted := status != nil && nextStatus == "pending approval"
	leavingDraft := curLower == "draft" && nextStatus != "draft"
	if live && !budgetCommitted && (moved || resubmitted || leavingDraft) {
		if err := p.applyPOEncumbrance(ctx, tx, id, newBudget, effReq, money(newTotal)); err != nil {
			return nil, err
		}
		poBudgetID = "" // the sync below must not move it again
	}

	// Keep the firm encumbrance (stage 2) in sync with status/total edits.
	// A changed budget or currency was rebooked above.
	if budgetCommitted && strings.TrimSpace(poBudgetID) != "" {
		newStatus := curStatus
		if status != nil {
			newStatus = strings.TrimSpace(*status)
		}
		ls := strings.ToLower(newStatus)
		switch {
		case ls == "rejected" || ls == "cancelled":
			// Release the open (un-received) encumbrance; recognized spend stays.
			if err := p.releasePOEncumbrance(ctx, tx, id, poBudgetID, money(curTotal), money(spentRecognized)); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET budget_committed = FALSE WHERE id = $1`, id); err != nil {
				return nil, err
			}
		case totalPtr != nil && !money(newTotal).Equal(money(curTotal)):
			decNew, decCur, decSpent := money(newTotal), money(curTotal), money(spentRecognized)
			if decNew.LessThan(decSpent) {
				return nil, fmt.Errorf("%w: purchase order total %s cannot be below recognized spend %s", ErrInvalidArgument, fmt2(decNew), fmt2(decSpent))
			}
			// The delta is booked in base at the PO's frozen rate, and an
			// increase is gated like a new commitment (other documents'
			// pre-commits count against the headroom).
			delta, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", id, decNew.Sub(decCur), false)
			if err != nil {
				return nil, err
			}
			var increase *budgetDecision
			if delta.IsPositive() {
				var bal envelopeBalances
				if err := tx.QueryRow(ctx, `SELECT allocated, pre_committed, committed, spent FROM budgets WHERE id = $1 FOR UPDATE`, poBudgetID).
					Scan(&bal.allocated, &bal.preCommitted, &bal.committed, &bal.spent); err != nil {
					if err != pgx.ErrNoRows {
						return nil, err
					}
				} else {
					dec, err := p.checkBudget(ctx, tx, poBudgetID, bal, delta)
					if err != nil {
						return nil, err
					}
					if dec.refuse {
						return nil, fmt.Errorf("%w: purchase order increase of %s (base) would exceed budget %s%s", ErrInvalidArgument, fmt2(delta), poBudgetID, dec.refusalNote())
					}
					increase = &dec
				}
			}
			if _, err := tx.Exec(ctx, `
				UPDATE budgets
				SET committed = GREATEST(committed + $2, 0),
				    remaining = allocated - pre_committed - GREATEST(committed + $2, 0) - spent
				WHERE id = $1`, poBudgetID, delta); err != nil {
				return nil, err
			}
			if increase != nil {
				if err := p.recordOverrun(ctx, tx, "purchase_order", id, docLabelFor(ctx, tx, "purchase_orders", id, "An order"), poBudgetID, delta, *increase); err != nil {
					return nil, err
				}
			}
			if err := p.enqueueBudgetCommitmentSnapshot(ctx, tx, poBudgetID); err != nil {
				return nil, err
			}
		}
	}

	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "update", id, detail,
	); err != nil {
		return nil, err
	}
	// Only an order the supplier was told about is news when it is cancelled.
	if nextStatus == "cancelled" && curLower == "approved" {
		if err := p.queueOrderMessage(ctx, tx, id, MsgOrderCancelled, "order_cancelled:"+id, auditUser, 0); err != nil {
			return nil, err
		}
	}
	// A detail that needs no new approval still changes the paper the supplier
	// holds: give them the next revision.
	issue, err := p.reissueIfReworded(ctx, tx, id, auditUser)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		if err := p.queueOrderMessage(ctx, tx, id, MsgOrderChanged, fmt.Sprintf("order_changed:%s:rev%d", id, issue.revision), auditUser, issue.id); err != nil {
			return nil, err
		}
	}

	// Build output
	var out models.Po
	var ca, ex *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT id, COALESCE(doc_no, ''), vendor_id, title, total, currency, status, payment_status, created_at, expected_date, COALESCE(budget_id::text, ''),
		       COALESCE(requisition_id::text, '')
		FROM purchase_orders WHERE id = $1`, id,
	).Scan(&out.ID, &out.DocNo, &out.VendorID, &out.Title, &out.Total, &out.Currency, &out.Status, &out.PaymentStatus, &ca, &ex, &out.BudgetID,
		&out.RequisitionID); err != nil {
		return nil, err
	}
	if ca != nil {
		out.CreatedAt = ca.UTC().Format("2006-01-02")
	}
	if ex != nil {
		out.ExpectedDate = ex.UTC().Format("2006-01-02")
	}
	items, err := loadPOLines(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	out.Items = items
	out.Warnings = editWarnings
	{
		one := []models.Po{out}
		if err := enrichPOs(ctx, tx, one); err != nil {
			return nil, err
		}
		out = one[0]
	}
	if err := attachPOPaymentTerms(ctx, tx, []*models.Po{&out}); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *Procurement) DeletePurchaseOrder(ctx context.Context, id string, auditUser string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var vendorID, poBudgetID string
	var poTotal, spentRecognized decimal.Decimal
	var budgetCommitted, issued bool
	if err := tx.QueryRow(ctx, `
		SELECT vendor_id, COALESCE(budget_id::text, ''), total, spent_recognized, budget_committed,
		       issued_vendor_id IS NOT NULL OR lower(btrim(status)) IN `+poIssuedSQL+`
		FROM purchase_orders WHERE id = $1 FOR UPDATE`, id,
	).Scan(&vendorID, &poBudgetID, &poTotal, &spentRecognized, &budgetCommitted, &issued); err != nil {
		if err == pgx.ErrNoRows {
			return ErrNotFound
		}
		return err
	}

	// A supplier may be holding this order. Cancelling keeps the record and, when
	// those emails are on, tells them; deleting would leave them with an order we
	// no longer know.
	if issued {
		return fmt.Errorf("%w: this order was issued to the supplier, so it cannot be deleted; cancel it instead", ErrConflict)
	}

	// Release the open firm encumbrance before deleting; recognized spend stays.
	if budgetCommitted {
		if err := p.releasePOEncumbrance(ctx, tx, id, poBudgetID, poTotal, spentRecognized); err != nil {
			return err
		}
	}

	ct, err := tx.Exec(ctx, `DELETE FROM purchase_orders WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}

	if vendorID != "" {
		if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = GREATEST(open_pos - 1, 0) WHERE id = $1`, vendorID); err != nil {
			return err
		}
	}

	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "delete", id, "purchase order deleted",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UpdateGrn supports clearing poId/receivedDate by passing pointers to "" (handlers do this).
// When lines is non-nil it replaces all received lines (rejected once the GRN's
// spend has been recognized, so a posted receipt's value can't be rewritten).
//
// qualityCritical, qcStatus, warehouse and notes (migration 032) are nil for
// "no change". The QC hold is re-evaluated on the row as it would stand after
// the update, so neither flipping the flag on a posted receipt nor posting a
// held one gets through.
func (p *Procurement) UpdateGrn(
	ctx context.Context,
	id string,
	vendorID, poID *string,
	receivedDate **time.Time,
	receivedBy, status *string,
	lines *[]models.GrnLine,
	qualityCritical *bool,
	qcStatus, warehouse, notes *string,
	auditUser string,
) (*models.Grn, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if vendorID != nil && strings.TrimSpace(*vendorID) == "" {
		return nil, fmt.Errorf("%w: vendorId is required", ErrInvalidArgument)
	}

	var poArg interface{}
	if poID == nil {
		poArg = nil
	} else if strings.TrimSpace(*poID) == "" {
		poArg = (*string)(nil)
	} else {
		s := strings.TrimSpace(*poID)
		poArg = s
	}
	// Absent = leave alone, present-and-nil = clear, present = set. A single
	// nullable parameter cannot carry all three (leave-alone and clear both
	// arrive as SQL NULL), so the clear travels as an explicit flag.
	setRdArg := receivedDate != nil
	var rdArg interface{}
	if receivedDate != nil && *receivedDate != nil {
		rdArg = **receivedDate
	} else {
		rdArg = (*time.Time)(nil)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// The status before this edit decides whether grn.posted goes out: only a
	// receipt that becomes Posted here, or a posted one whose lines change, is
	// news to warehouse and finance. Re-emitting on a notes edit drafted a second
	// warehouse intake and a second GR/IR accrual for the same delivery.
	var prevStatus, prevVendor, prevWarehouse string
	var prevPO *string
	var prevDate *time.Time
	var prevRecognized bool
	if err := tx.QueryRow(ctx, `SELECT status, vendor_id::text, po_id::text, budget_recognized, received_date, COALESCE(warehouse, '') FROM grns WHERE id = $1 FOR UPDATE`, id).
		Scan(&prevStatus, &prevVendor, &prevPO, &prevRecognized, &prevDate, &prevWarehouse); err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}
	wasPosted := grnPosted(prevStatus)
	if err := assertGrnStatusChange(prevStatus, status); err != nil {
		return nil, err
	}
	if wasPosted {
		if err := assertPostedGrnEdit(prevVendor, prevPO, prevDate, prevWarehouse, vendorID, poID, receivedDate, status, warehouse); err != nil {
			return nil, err
		}
	}

	// Moving the receipt to another PO: the new PO must be receivable, and a
	// receipt whose spend is already recognised against the old PO cannot move,
	// or the reversal would hit the wrong order.
	if poID != nil && strings.TrimSpace(*poID) != deref(prevPO) {
		if prevRecognized {
			return nil, fmt.Errorf("%w: receipt is posted against PO %s and cannot move to another order; %s", ErrConflict, deref(prevPO), undoPostedReceipt)
		}
		if err := p.assertPOReceivable(ctx, tx, *poID); err != nil {
			return nil, err
		}
	}
	// Status is stored canonical; a row still carrying a legacy casing is
	// normalised by any edit.
	nextStatus := canonicalGrnStatus(prevStatus)
	if status != nil {
		if c := canonicalGrnStatus(*status); c != "" {
			nextStatus = c
		}
	}
	status = &nextStatus

	ct, err := tx.Exec(ctx, `
		UPDATE grns SET
			po_id = CASE WHEN $2::text IS NULL THEN po_id ELSE NULLIF($2::text, '')::uuid END,
			vendor_id = COALESCE($3, vendor_id),
			received_date = CASE WHEN $11::bool THEN $4::date ELSE received_date END,
			received_by = COALESCE($5, received_by),
			status = COALESCE($6, status),
			quality_critical = COALESCE($7, quality_critical),
			qc_status = COALESCE($8, qc_status),
			warehouse = COALESCE($9, warehouse),
			notes = COALESCE($10, notes)
		WHERE id = $1`,
		id, poArg, vendorID, rdArg, receivedBy, status, qualityCritical, trimPtr(qcStatus), trimPtr(warehouse), trimPtr(notes), setRdArg,
	)
	if err != nil {
		return nil, err
	}
	if ct.RowsAffected() == 0 {
		return nil, ErrNotFound
	}

	// QC hold, evaluated on the row as updated (the tx rolls back on refusal).
	{
		var st, qc string
		var critical bool
		if err := tx.QueryRow(ctx, `SELECT status, quality_critical, qc_status FROM grns WHERE id = $1`, id).
			Scan(&st, &critical, &qc); err != nil {
			return nil, err
		}
		if err := grnQCGate(st, critical, qc); err != nil {
			return nil, err
		}
	}

	// Replace received lines when supplied — but not after the receipt's spend
	// has been recognized (a posted receipt's lines are final).
	if lines != nil {
		var alreadyRecognized bool
		if err := tx.QueryRow(ctx, `SELECT budget_recognized FROM grns WHERE id = $1`, id).Scan(&alreadyRecognized); err != nil {
			return nil, err
		}
		if alreadyRecognized {
			return nil, fmt.Errorf("%w: cannot edit lines of a posted/recognized GRN", ErrInvalidArgument)
		}
		if err := assertNoReturns(ctx, tx, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM grn_lines WHERE grn_id = $1`, id); err != nil {
			return nil, err
		}
		if err := insertGrnLines(ctx, tx, id, *lines); err != nil {
			return nil, err
		}
		// The sign-off was for the old lines.
		if err := clearServiceAcceptance(ctx, tx, id); err != nil {
			return nil, err
		}
	}

	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "update", id, "grn updated",
	); err != nil {
		return nil, err
	}

	var out models.Grn
	var poOut *string
	var rd *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT id, COALESCE(doc_no, ''), po_id, vendor_id, received_date, received_by, status, quality_critical, qc_status, warehouse, notes
		FROM grns WHERE id = $1`, id).
		Scan(&out.ID, &out.DocNo, &poOut, &out.VendorID, &rd, &out.ReceivedBy, &out.Status,
			&out.QualityCritical, &out.QCStatus, &out.Warehouse, &out.Notes); err != nil {
		return nil, err
	}
	out.PoID = poOut
	if rd != nil {
		out.ReceivedDate = rd.UTC().Format("2006-01-02")
	}
	newPO := deref(out.PoID)
	poMoved := newPO != deref(prevPO)
	if poMoved {
		if err := clearServiceAcceptance(ctx, tx, id); err != nil {
			return nil, err
		}
		// The lines named lines of the old order.
		if lines == nil {
			if _, err := tx.Exec(ctx, `UPDATE grn_lines SET po_line_id = NULL WHERE grn_id = $1`, id); err != nil {
				return nil, err
			}
		}
	}
	// A cancelled or rejected receipt is never held up by what it says.
	if newPO != "" && nextStatus != "Cancelled" && nextStatus != "Rejected" {
		if poMoved || out.VendorID != prevVendor {
			if err := assertGrnSupplier(ctx, tx, newPO, out.VendorID); err != nil {
				return nil, err
			}
		}
		if !prevRecognized && !grnPosted(nextStatus) && (poMoved || lines != nil) {
			if _, err := p.settleGrnLines(ctx, tx, id, newPO, false); err != nil {
				return nil, err
			}
		}
	}
	if err := p.recognizePOSpendOnReceipt(ctx, tx, &out); err != nil {
		return nil, err
	}
	if !wasPosted || lines != nil {
		if err := p.enqueueGrnPosted(ctx, tx, &out); err != nil {
			return nil, err
		}
	}
	for _, po := range []string{deref(prevPO), deref(out.PoID)} {
		if err := p.refreshInvoiceMatchesForPO(ctx, tx, po); err != nil {
			return nil, err
		}
	}
	if out.Lines, err = loadGrnLines(ctx, tx, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p *Procurement) DeleteGrn(ctx context.Context, id string, auditUser string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Reverse any recognized spend before the receipt (and its lines) are gone.
	var poOut *string
	var grnStatus string
	if err := tx.QueryRow(ctx, `SELECT po_id, status FROM grns WHERE id = $1`, id).Scan(&poOut, &grnStatus); err != nil {
		if err == pgx.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	if err := assertGrnDeletable(grnStatus); err != nil {
		return err
	}
	// An invoice matched to the receipt, or a supplier return raised from it,
	// keeps it (both links are ON DELETE RESTRICT). Say so instead of letting
	// the delete fail as a 500.
	var invoices, returns int
	if err := tx.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM invoices WHERE grn_id = $1),
		       (SELECT count(*) FROM supplier_returns WHERE grn_id = $1)`, id).Scan(&invoices, &returns); err != nil {
		return err
	}
	if invoices > 0 {
		return fmt.Errorf("%w: this receipt is matched to %d invoice(s); it cannot be deleted", ErrConflict, invoices)
	}
	if returns > 0 {
		return fmt.Errorf("%w: %d supplier return(s) were raised from this receipt; it cannot be deleted", ErrConflict, returns)
	}
	// Pass a non-Posted status so recognize() takes the reversal branch.
	if err := p.recognizePOSpendOnReceipt(ctx, tx, &models.Grn{ID: id, PoID: poOut, Status: "Deleted"}); err != nil {
		return err
	}

	// A delivery note received into this receipt is open again.
	if _, err := tx.Exec(ctx, `UPDATE delivery_notes SET status = 'Submitted', grn_id = NULL WHERE grn_id = $1`, id); err != nil {
		return err
	}
	ct, err := tx.Exec(ctx, `DELETE FROM grns WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := p.refreshInvoiceMatchesForPO(ctx, tx, deref(poOut)); err != nil {
		return err
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditUser, "delete", id, "grn deleted",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// trimPtr trims a PATCH string field in place, leaving nil (no change) alone.
func trimPtr(v *string) *string {
	if v == nil {
		return nil
	}
	s := strings.TrimSpace(*v)
	return &s
}
