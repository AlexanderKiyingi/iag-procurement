package repo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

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
	if err := tx.QueryRow(ctx, `
		SELECT id, sku, name, category, uom, stock, reorder, last_price, currency, preferred_vendor_id, attrs
		FROM items WHERE id = $1`, id,
	).Scan(&out.ID, &out.SKU, &out.Name, &out.Category, &out.UOM, &out.Stock, &out.Reorder, &out.LastPrice, &out.Currency, &prefOut, &out.Attrs); err != nil {
		return nil, err
	}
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

	// Update budget; if allocated changes, recompute remaining from the existing
	// three-stage balances. remaining = allocated - pre_committed - committed - spent
	ct, err := tx.Exec(ctx, `
		UPDATE budgets b SET
			code = COALESCE($2, code),
			period = COALESCE($3, period),
			allocated = COALESCE($4, allocated),
			dept = COALESCE($5, dept),
			remaining = (COALESCE($4, allocated) - pre_committed - committed - spent)
		WHERE id = $1`,
		id, code, period, allocated, dept,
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
		auditUser, "update", id, "budget updated",
	); err != nil {
		return nil, err
	}

	var out models.Budget
	if err := tx.QueryRow(ctx, `
		SELECT id, code, period, allocated, pre_committed, committed, spent, remaining, dept FROM budgets WHERE id = $1`, id,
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

	ct, err := tx.Exec(ctx, `DELETE FROM budgets WHERE id = $1`, id)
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
		auditUser, "delete", id, "budget deleted",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// UpdateRfq supports replacing invited list. dueDate: if present and nil => clear. winnerVendorID: if non-nil and points to "" => clear.
// requisitionID: if non-nil and points to "" => clear.
func (p *Procurement) UpdateRfq(
	ctx context.Context,
	id string,
	title, status *string,
	dueDate **time.Time,
	winnerVendorID *string,
	invitedVendorIDs *[]string,
	requisitionID *string,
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
		s := strings.TrimSpace(*requisitionID)
		reqArg = s // empty clears (NULLIF below)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	ct, err := tx.Exec(ctx, `
		UPDATE rfqs SET
			title = COALESCE($2, title),
			status = COALESCE($3, status),
			due_date = CASE WHEN $8::bool THEN $4::date ELSE due_date END,
			winner_vendor_id = CASE WHEN $5::text IS NULL THEN winner_vendor_id ELSE NULLIF($5::text, '')::uuid END,
			invited_vendor_ids = CASE WHEN $6::uuid[] IS NULL THEN invited_vendor_ids ELSE $6::uuid[] END,
			requisition_id = CASE WHEN $7::text IS NULL THEN requisition_id ELSE NULLIF($7::text, '')::uuid END
		WHERE id = $1`,
		id, title, status, dueArg, winnerArg, invitedArg, reqArg, setDueArg,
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
		auditUser, "update", id, "rfq updated",
	); err != nil {
		return nil, err
	}

	var out models.Rfq
	var due, created *time.Time
	var winner *string
	if err := tx.QueryRow(ctx, `
		SELECT id, COALESCE(doc_no, ''), title, status, due_date, created_at, winner_vendor_id, invited_vendor_ids, COALESCE(requisition_id::text, '')
		FROM rfqs WHERE id = $1`, id,
	).Scan(&out.ID, &out.DocNo, &out.Title, &out.Status, &due, &created, &winner, &out.InvitedVendors, &out.RequisitionID); err != nil {
		return nil, err
	}
	out.DueDate = ""
	out.CreatedAt = ""
	if due != nil {
		out.DueDate = due.UTC().Format("2006-01-02")
	}
	if created != nil {
		out.CreatedAt = created.UTC().Format("2006-01-02")
	}
	out.WinnerVendor = winner

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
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

	ct, err := tx.Exec(ctx, `
		UPDATE contracts SET
			vendor_id = COALESCE($2, vendor_id),
			title = COALESCE($3, title),
			start_date = CASE WHEN $10::bool THEN $4::date ELSE start_date END,
			end_date = CASE WHEN $11::bool THEN $5::date ELSE end_date END,
			value = COALESCE($6, value),
			currency = COALESCE($7, currency),
			status = COALESCE($8, status),
			committed_volume = COALESCE($9, committed_volume)
		WHERE id = $1`,
		id, vendorID, title, sdArg, edArg, value, currency, status, committedVolume, setSdArg, setEdArg,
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
		SELECT id, COALESCE(doc_no, ''), vendor_id, title, start_date, end_date, value, currency, status, committed_volume
		FROM contracts WHERE id = $1`, id,
	).Scan(&out.ID, &out.DocNo, &out.VendorID, &out.Title, &sd, &ed, &out.Value, &out.Currency, &out.Status, &out.CommittedVolume); err != nil {
		return nil, err
	}
	if sd != nil {
		out.StartDate = sd.UTC().Format("2006-01-02")
	}
	if ed != nil {
		out.EndDate = ed.UTC().Format("2006-01-02")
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
func (p *Procurement) UpdateInvoice(
	ctx context.Context,
	id string,
	invoiceNo, vendorID, poID *string,
	amount *float64,
	currency, status, matchStatus *string,
	invoiceDate **time.Time,
	varianceResolution *string,
	dueDate **time.Time,
	auditUser string,
) (*models.Invoice, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	if vendorID != nil && strings.TrimSpace(*vendorID) == "" {
		return nil, fmt.Errorf("%w: vendorId is required", ErrInvalidArgument)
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
	// Three states: absent (leave alone), present-and-nil (clear), present
	// (set). A single nullable parameter cannot carry all three — "leave
	// alone" and "clear" both arrive as SQL NULL — so the clear travels as an
	// explicit flag alongside the value.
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

	ct, err := tx.Exec(ctx, `
		UPDATE invoices SET
			invoice_no = CASE WHEN $2::text IS NULL THEN invoice_no ELSE $2::text END,
			vendor_id = COALESCE($3, vendor_id),
			po_id = CASE WHEN $4::text IS NULL THEN po_id ELSE NULLIF($4::text, '')::uuid END,
			amount = COALESCE($5, amount),
			currency = COALESCE($6, currency),
			status = COALESCE($7, status),
			match_status = COALESCE($8, match_status),
			invoice_date = CASE WHEN $13::bool THEN $9::date ELSE invoice_date END,
			variance_resolution = COALESCE($10, variance_resolution),
			due_date = CASE WHEN $12::bool THEN $11::date ELSE due_date END
		WHERE id = $1`,
		id, invNoArg, vendorID, poArg, amount, currency, status, matchStatus, dateArg, resolutionArg, dueArg, setDue, setDateArg,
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
		auditUser, "update", id, "invoice updated",
	); err != nil {
		return nil, err
	}

	var out models.Invoice
	var invNoOut *string
	var poOut, grnOut *string
	var dt, pdt, ddt *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT id, COALESCE(invoice_no, ''), invoice_no, vendor_id, po_id, grn_id, amount, amount_paid, currency, status, match_status, invoice_date,
		       payment_date, payment_method, variance_resolution, due_date
		FROM invoices WHERE id = $1`, id,
	).Scan(&out.ID, &out.DocNo, &invNoOut, &out.VendorID, &poOut, &grnOut, &out.Amount, &out.AmountPaid, &out.Currency, &out.Status, &out.MatchStatus, &dt,
		&pdt, &out.PaymentMethod, &out.VarianceResolution, &ddt); err != nil {
		return nil, err
	}
	out.InvoiceNo = invNoOut
	out.PoID = poOut
	out.GrnID = grnOut
	if dt != nil {
		out.InvoiceDate = dt.UTC().Format("2006-01-02")
	}
	out.PaymentDate = dayStr(pdt)
	out.DueDate = dayStr(ddt)

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &out, nil
}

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
	ct, err := tx.Exec(ctx, `DELETE FROM invoices WHERE id = $1`, id)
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
	var curVendor, createdBy, curStatus, poBudgetID string
	var curTotal, spentRecognized float64
	var budgetCommitted bool
	if err := tx.QueryRow(ctx, `
		SELECT vendor_id, COALESCE(created_by, ''), status, COALESCE(budget_id::text, ''), total, spent_recognized, budget_committed
		FROM purchase_orders WHERE id = $1 FOR UPDATE`, id,
	).Scan(&curVendor, &createdBy, &curStatus, &poBudgetID, &curTotal, &spentRecognized, &budgetCommitted); err != nil {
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

	// If lines are provided, replace and recompute total.
	var totalPtr *float64
	if lines != nil {
		var total float64
		for _, ln := range *lines {
			if ln.Qty <= 0 || ln.Price < 0 || strings.TrimSpace(ln.ItemID) == "" {
				return nil, fmt.Errorf("%w: invalid line qty/price/itemId", ErrInvalidArgument)
			}
			total += ln.Qty * ln.Price
		}
		totalPtr = &total
		if _, err := tx.Exec(ctx, `DELETE FROM po_lines WHERE po_id = $1`, id); err != nil {
			return nil, err
		}
		for _, ln := range *lines {
			if _, err := tx.Exec(ctx, `INSERT INTO po_lines (po_id, item_id, qty, unit_price) VALUES ($1,$2,$3,$4)`,
				id, strings.TrimSpace(ln.ItemID), ln.Qty, ln.Price,
			); err != nil {
				return nil, err
			}
		}
	}

	newVendor := curVendor
	if vendorID != nil {
		newVendor = strings.TrimSpace(*vendorID)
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

	// Adjust vendor open_pos if vendor changed — and refuse moving an order
	// to a supplier procurement has suspended for quality.
	if newVendor != curVendor {
		if suspended, err := supplierSuspended(ctx, tx, newVendor); err != nil {
			return nil, err
		} else if suspended {
			return nil, ErrSupplierSuspended
		}
		if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = GREATEST(open_pos - 1, 0) WHERE id = $1`, curVendor); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = open_pos + 1 WHERE id = $1`, newVendor); err != nil {
			return nil, err
		}
	}

	// A changed total sends an approved (or part-signed) PO back for approval
	// with its signatures cleared; so does a resubmission.
	if (totalPtr != nil && floatChanged(totalPtr, curTotal)) || (status != nil && *status == "Pending Approval") {
		if err := voidPOSignatures(ctx, tx, id); err != nil {
			return nil, err
		}
		if curLower == "approved" && (status == nil || *status != "Cancelled") {
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET status = 'Pending Approval' WHERE id = $1`, id); err != nil {
				return nil, err
			}
		}
	}
	// A rejected/released PO resubmitted for approval books its encumbrance again.
	if status != nil && *status == "Pending Approval" && !budgetCommitted {
		newTotal := curTotal
		if totalPtr != nil {
			newTotal = *totalPtr
		}
		budgetForPO := poBudgetID
		if budgetID != nil {
			budgetForPO = strings.TrimSpace(*budgetID)
		}
		if err := p.applyPOEncumbrance(ctx, tx, id, budgetForPO, "", newTotal); err != nil {
			return nil, err
		}
		budgetCommitted = false // the sync below must not move it again
		poBudgetID = ""
	}

	// Keep the firm encumbrance (stage 2) in sync with status/total edits.
	// Operates on the PO's original budget; changing budget_id does not move an
	// existing encumbrance (unsupported edge — re-budget via reject + re-raise).
	if budgetCommitted && strings.TrimSpace(poBudgetID) != "" {
		newStatus := curStatus
		if status != nil {
			newStatus = strings.TrimSpace(*status)
		}
		newTotal := curTotal
		if totalPtr != nil {
			newTotal = *totalPtr
		}
		ls := strings.ToLower(newStatus)
		switch {
		case ls == "rejected" || ls == "cancelled":
			// Release the open (un-received) encumbrance; recognized spend stays.
			if err := p.releasePOEncumbrance(ctx, tx, id, poBudgetID, curTotal, spentRecognized); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET budget_committed = FALSE WHERE id = $1`, id); err != nil {
				return nil, err
			}
		case totalPtr != nil && newTotal != curTotal:
			if newTotal < spentRecognized-0.005 {
				return nil, fmt.Errorf("%w: purchase order total %.2f cannot be below recognized spend %.2f", ErrInvalidArgument, newTotal, spentRecognized)
			}
			// The delta is booked in base at the PO's frozen rate, and an
			// increase is gated like a new commitment (other documents'
			// pre-commits count against the headroom).
			delta, err := p.stampedBaseAmount(ctx, tx, "purchase_orders", id, newTotal-curTotal, false)
			if err != nil {
				return nil, err
			}
			if delta > 0 {
				var allocated, pre, committed, spent float64
				if err := tx.QueryRow(ctx, `SELECT allocated, pre_committed, committed, spent FROM budgets WHERE id = $1 FOR UPDATE`, poBudgetID).
					Scan(&allocated, &pre, &committed, &spent); err != nil {
					if err != pgx.ErrNoRows {
						return nil, err
					}
				} else if committed+delta+spent+pre-allocated > 0.005 {
					return nil, fmt.Errorf("%w: purchase order increase of %.2f (base) would exceed budget %s", ErrInvalidArgument, delta, poBudgetID)
				}
			}
			if _, err := tx.Exec(ctx, `
				UPDATE budgets
				SET committed = GREATEST(committed + $2, 0),
				    remaining = allocated - pre_committed - GREATEST(committed + $2, 0) - spent
				WHERE id = $1`, poBudgetID, delta); err != nil {
				return nil, err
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
		auditUser, "update", id, "purchase order updated",
	); err != nil {
		return nil, err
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
	out.Items = []models.PoLine{}
	rows, err := tx.Query(ctx, `SELECT item_id, qty, unit_price FROM po_lines WHERE po_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var itemID string
		var qty, price float64
		if err := rows.Scan(&itemID, &qty, &price); err != nil {
			rows.Close()
			return nil, err
		}
		out.Items = append(out.Items, models.PoLine{ItemID: itemID, Qty: qty, Price: price})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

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
	var poTotal, spentRecognized float64
	var budgetCommitted bool
	if err := tx.QueryRow(ctx, `
		SELECT vendor_id, COALESCE(budget_id::text, ''), total, spent_recognized, budget_committed
		FROM purchase_orders WHERE id = $1 FOR UPDATE`, id,
	).Scan(&vendorID, &poBudgetID, &poTotal, &spentRecognized, &budgetCommitted); err != nil {
		if err == pgx.ErrNoRows {
			return ErrNotFound
		}
		return err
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
	var prevStatus string
	if err := tx.QueryRow(ctx, `SELECT status FROM grns WHERE id = $1 FOR UPDATE`, id).Scan(&prevStatus); err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}
	wasPosted := strings.TrimSpace(prevStatus) == "Posted"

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
	// has been recognized (that value is locked in until un-post).
	if lines != nil {
		var alreadyRecognized bool
		if err := tx.QueryRow(ctx, `SELECT budget_recognized FROM grns WHERE id = $1`, id).Scan(&alreadyRecognized); err != nil {
			return nil, err
		}
		if alreadyRecognized {
			return nil, fmt.Errorf("%w: cannot edit lines of a posted/recognized GRN", ErrInvalidArgument)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM grn_lines WHERE grn_id = $1`, id); err != nil {
			return nil, err
		}
		for _, ln := range *lines {
			if strings.TrimSpace(ln.ItemID) == "" || ln.Qty <= 0 || ln.UnitPrice < 0 {
				return nil, fmt.Errorf("%w: invalid grn line qty/price/itemId", ErrInvalidArgument)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO grn_lines (grn_id, item_id, qty, unit_price) VALUES ($1,$2,$3,$4)`,
				id, strings.TrimSpace(ln.ItemID), ln.Qty, ln.UnitPrice,
			); err != nil {
				return nil, err
			}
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
	if err := p.recognizePOSpendOnReceipt(ctx, tx, &out); err != nil {
		return nil, err
	}
	if !wasPosted || lines != nil {
		if err := p.enqueueGrnPosted(ctx, tx, &out); err != nil {
			return nil, err
		}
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
	// Pass a non-Posted status so recognize() takes the reversal branch.
	if err := p.recognizePOSpendOnReceipt(ctx, tx, &models.Grn{ID: id, PoID: poOut, Status: "Deleted"}); err != nil {
		return err
	}

	ct, err := tx.Exec(ctx, `DELETE FROM grns WHERE id = $1`, id)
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
