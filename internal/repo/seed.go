package repo

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"iag-procurement/backend/internal/models"
)

type Seed struct {
	pool *pgxpool.Pool
}

func NewSeed(pool *pgxpool.Pool) *Seed {
	return &Seed{pool: pool}
}

func fdate(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2006-01-02")
}

func fatime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04")
}

func (s *Seed) Load(ctx context.Context) (*models.SeedData, error) {
	out := &models.SeedData{}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, code, name, logo, category, contact, email, phone, country, terms, rating, status, total_spend, open_pos,
		       `+vendorQualityCols+`
		FROM vendors ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("vendors: %w", err)
		}
		for rows.Next() {
			var v models.Vendor
			var reasons []byte
			if err := rows.Scan(append([]any{&v.ID, &v.Code, &v.Name, &v.Logo, &v.Category, &v.Contact, &v.Email, &v.Phone, &v.Country, &v.Terms, &v.Rating, &v.Status, &v.TotalSpend, &v.OpenPOs}, vendorQualityDest(&v, &reasons)...)...); err != nil {
				rows.Close()
				return nil, err
			}
			finishVendorQuality(&v, reasons)
			out.Vendors = append(out.Vendors, v)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, sku, name, category, uom, stock, reorder, last_price, currency, preferred_vendor_id, attrs,
		       COALESCE(finance_item_id::text, ''), finance_status, over_receipt_pct::float8, units
		FROM items ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("items: %w", err)
		}
		for rows.Next() {
			var it models.Item
			var pref *string
			var rawUnits []byte
			// The seed payload is a read path too; an item whose bag is only
			// returned by the paginated list would appear to lose it here.
			if err := rows.Scan(&it.ID, &it.SKU, &it.Name, &it.Category, &it.UOM, &it.Stock, &it.Reorder, &it.LastPrice, &it.Currency, &pref, &it.Attrs,
				&it.FinanceItemID, &it.FinanceStatus, &it.OverReceiptPct, &rawUnits); err != nil {
				rows.Close()
				return nil, err
			}
			setItemUnits(&it, rawUnits)
			if pref != nil {
				it.PreferredVendor = *pref
			}
			out.Items = append(out.Items, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, code, period, allocated, pre_committed, committed, spent, remaining, dept, period_end, period_closed_at
		FROM budgets ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("budgets: %w", err)
		}
		for rows.Next() {
			var b models.Budget
			var periodEnd, periodClosedAt *time.Time
			if err := rows.Scan(&b.ID, &b.Code, &b.Period, &b.Allocated, &b.PreCommitted, &b.Committed, &b.Spent, &b.Remaining, &b.Dept, &periodEnd, &periodClosedAt); err != nil {
				rows.Close()
				return nil, err
			}
			b.PeriodEnd = fdate(periodEnd)
			if periodClosedAt != nil {
				b.PeriodClosedAt = periodClosedAt.UTC().Format(time.RFC3339)
			}
			out.Budgets = append(out.Budgets, b)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(doc_no, ''), upstream_approval, title, dept, requester, priority, status, created_at, needed_by, total, currency, COALESCE(budget_id::text, ''),
		       COALESCE(pm_requisition_id, ''), notes, origin_system, origin_ref
		FROM requisitions ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("requisitions: %w", err)
		}
		for rows.Next() {
			var r models.Requisition
			var ca, nb *time.Time
			if err := rows.Scan(&r.ID, &r.DocNo, &r.UpstreamApproval, &r.Title, &r.Dept, &r.Requester, &r.Priority, &r.Status, &ca, &nb, &r.Total, &r.Currency, &r.BudgetID,
				&r.PMRequisitionID, &r.Notes, &r.OriginSystem, &r.OriginRef); err != nil {
				rows.Close()
				return nil, err
			}
			r.CreatedAt = fdate(ca)
			r.NeededBy = fdate(nb)
			out.Requisitions = append(out.Requisitions, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `SELECT `+rfqSelectCols+` FROM rfqs ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("rfqs: %w", err)
		}
		for rows.Next() {
			q, err := scanRfq(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out.Rfqs = append(out.Rfqs, q)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if err := attachRfqLines(ctx, s.pool, out.Rfqs); err != nil {
			return nil, fmt.Errorf("rfq_lines: %w", err)
		}
	}

	linesByPO := map[string][]models.PoLine{}
	{
		rows, err := s.pool.Query(ctx, `SELECT po_id, id, COALESCE(item_id::text, ''), description, uom, work_order_num, qty, unit_price, received_qty, closed_qty FROM po_lines ORDER BY po_id, id`)
		if err != nil {
			return nil, fmt.Errorf("po_lines: %w", err)
		}
		for rows.Next() {
			var poID string
			var ln models.PoLine
			if err := rows.Scan(&poID, &ln.ID, &ln.ItemID, &ln.Description, &ln.UOM, &ln.WorkOrderNum, &ln.Qty, &ln.Price, &ln.ReceivedQty, &ln.ClosedQty); err != nil {
				rows.Close()
				return nil, err
			}
			linesByPO[poID] = append(linesByPO[poID], ln)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(doc_no, ''), vendor_id, title, total, currency, status, payment_status, created_at, expected_date, COALESCE(budget_id::text, ''),
		       COALESCE(requisition_id::text, '')
		FROM purchase_orders ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("purchase_orders: %w", err)
		}
		for rows.Next() {
			var p models.Po
			var ca, ex *time.Time
			if err := rows.Scan(&p.ID, &p.DocNo, &p.VendorID, &p.Title, &p.Total, &p.Currency, &p.Status, &p.PaymentStatus, &ca, &ex, &p.BudgetID,
				&p.RequisitionID); err != nil {
				rows.Close()
				return nil, err
			}
			p.CreatedAt = fdate(ca)
			p.ExpectedDate = fdate(ex)
			p.Items = linesByPO[p.ID]
			if p.Items == nil {
				p.Items = []models.PoLine{}
			}
			out.Pos = append(out.Pos, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	if err := enrichPOs(ctx, s.pool, out.Pos); err != nil {
		return nil, fmt.Errorf("purchase_orders: %w", err)
	}

	linesByGRN := map[string][]models.GrnLine{}
	{
		rows, err := s.pool.Query(ctx, `SELECT grn_id, COALESCE(item_id::text, ''), description, qty, unit_price, po_line_id, id FROM grn_lines ORDER BY grn_id, id`)
		if err != nil {
			return nil, fmt.Errorf("grn_lines: %w", err)
		}
		for rows.Next() {
			var grnID string
			var ln models.GrnLine
			if err := rows.Scan(&grnID, &ln.ItemID, &ln.Description, &ln.Qty, &ln.UnitPrice, &ln.PoLineID, &ln.ID); err != nil {
				rows.Close()
				return nil, err
			}
			linesByGRN[grnID] = append(linesByGRN[grnID], ln)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(doc_no, ''), po_id, vendor_id, received_date, received_by, status, quality_critical, qc_status, warehouse, notes
		FROM grns ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("grns: %w", err)
		}
		for rows.Next() {
			var g models.Grn
			var poID *string
			var rd *time.Time
			if err := rows.Scan(&g.ID, &g.DocNo, &poID, &g.VendorID, &rd, &g.ReceivedBy, &g.Status,
				&g.QualityCritical, &g.QCStatus, &g.Warehouse, &g.Notes); err != nil {
				rows.Close()
				return nil, err
			}
			g.PoID = poID
			g.ReceivedDate = fdate(rd)
			g.Lines = linesByGRN[g.ID]
			out.Grns = append(out.Grns, g)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if err := attachServiceAcceptance(ctx, s.pool, grnPtrs(out.Grns)); err != nil {
			return nil, fmt.Errorf("grns: %w", err)
		}
	}

	{
		rows, err := s.pool.Query(ctx, `SELECT `+invoiceSelectCols+` FROM invoices ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("invoices: %w", err)
		}
		for rows.Next() {
			inv, err := scanInvoice(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out.Invoices = append(out.Invoices, inv)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(doc_no, ''), COALESCE(vendor_id::text, ''), title, start_date, end_date, value, currency, status, committed_volume, notes FROM contracts ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("contracts: %w", err)
		}
		for rows.Next() {
			var ct models.Contract
			var sd, ed *time.Time
			if err := rows.Scan(&ct.ID, &ct.DocNo, &ct.VendorID, &ct.Title, &sd, &ed, &ct.Value, &ct.Currency, &ct.Status, &ct.CommittedVolume, &ct.Notes); err != nil {
				rows.Close()
				return nil, err
			}
			ct.StartDate = fdate(sd)
			ct.EndDate = fdate(ed)
			out.Contracts = append(out.Contracts, ct)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, reference, invoice_id, vendor_id, amount, currency, pay_date, method, reference, status, initiated_by
		FROM payments ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("payments: %w", err)
		}
		for rows.Next() {
			var p models.Payment
			var pd *time.Time
			if err := rows.Scan(&p.ID, &p.DocNo, &p.InvoiceID, &p.VendorID, &p.Amount, &p.Currency, &pd, &p.Method, &p.Reference, &p.Status, &p.InitiatedBy); err != nil {
				rows.Close()
				return nil, err
			}
			p.Date = fdate(pd)
			out.Payments = append(out.Payments, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	{
		rows, err := s.pool.Query(ctx, `
		SELECT id, ts, username, action, target, detail FROM audit_entries ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("audit: %w", err)
		}
		for rows.Next() {
			var a models.AuditEntry
			var ts time.Time
			if err := rows.Scan(&a.ID, &ts, &a.User, &a.Action, &a.Target, &a.Detail); err != nil {
				rows.Close()
				return nil, err
			}
			a.Timestamp = fatime(ts)
			out.Audit = append(out.Audit, a)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	// Migration 044 columns, attached by id (see frontend_parity.go).
	if err := attachRequisitionAssignments(ctx, s.pool, requisitionPtrs(out.Requisitions)); err != nil {
		return nil, fmt.Errorf("requisition assignments: %w", err)
	}
	if err := attachPOPaymentTerms(ctx, s.pool, poPtrs(out.Pos)); err != nil {
		return nil, fmt.Errorf("po payment terms: %w", err)
	}
	if err := attachContractLinks(ctx, s.pool, contractPtrs(out.Contracts)); err != nil {
		return nil, fmt.Errorf("contract links: %w", err)
	}

	return out, nil
}
