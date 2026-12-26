package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// RecordLowStockSignal appends an audit entry when warehouse reports below-minimum stock.
func (p *Procurement) RecordLowStockSignal(ctx context.Context, data map[string]any) error {
	sku, _ := data["sku"].(string)
	qty, _ := data["qty"].(float64)
	minQty, _ := data["min_qty"].(float64)
	detail := fmt.Sprintf("Low stock signal sku=%s qty=%.2f min=%.2f", sku, qty, minQty)
	_, err := p.pool.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ('iag-warehouse', 'warehouse.stock.below_minimum', $1, $2)`,
		sku, detail)
	return err
}

// OriginWarehouse is the origin_system of requisitions the warehouse low-stock
// check raises.
const OriginWarehouse = "warehouse"

// LowStock is one below-minimum item as the warehouse lowstock job reports it.
type LowStock struct {
	SKU        string
	Name       string
	UOM        string
	BinCode    string
	Department string // the department charged (may be inferred by the warehouse)
	// StockDepartment is the department whose stock pool is low; "" is the
	// General pool. Only meaningful when HasStockDepartment is true: older
	// warehouses do not send the field at all.
	StockDepartment    string
	HasStockDepartment bool
	// FacilityCode / FacilityName name the warehouse site that is low; empty
	// for the central pool (the only behaviour before per-site low stock).
	// FacilityDepartment is the department the site belongs to; it is charged
	// when the event names no department itself.
	FacilityCode       string
	FacilityName       string
	FacilityDepartment string
	Qty                float64
	MinQty             float64
	MaxQty             float64 // 0 when the warehouse sends none (omitted or null)
	ReorderQty         float64
}

// ParseLowStock reads a warehouse.stock.below_minimum payload. Numbers may come
// as JSON numbers or as decimal strings; a missing or null number (the
// warehouse omits max_qty when no maximum is set) reads as 0. stock_department
// counts as present whenever the key is there, even "" or null (the General
// pool).
func ParseLowStock(data map[string]any) LowStock {
	str := func(k string) string { s, _ := data[k].(string); return strings.TrimSpace(s) }
	num := func(k string) float64 {
		switch v := data[k].(type) {
		case float64:
			return v
		case string:
			f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return f
		}
		return 0
	}
	_, hasPool := data["stock_department"]
	return LowStock{
		SKU: str("sku"), Name: str("name"), UOM: str("uom"), BinCode: str("bin_code"),
		Department:      str("department"),
		StockDepartment: str("stock_department"), HasStockDepartment: hasPool,
		FacilityCode: str("facility_code"), FacilityName: str("facility_name"), FacilityDepartment: str("facility_department"),
		Qty: num("qty"), MinQty: num("min_qty"), MaxQty: num("max_qty"), ReorderQty: num("reorder_qty"),
	}
}

// LowStockSharedDeptSetting is the in-app setting naming the department that
// pays for restocking shared (General) stock: a JSON string holding an HR
// department code, or "".
const LowStockSharedDeptSetting = "lowstock.shared-department"

// lowStockSharedDeptTTL is how long a read of the setting is reused, so a
// change in the app takes effect within seconds, without a redeploy.
const lowStockSharedDeptTTL = 30 * time.Second

// usesSharedDept reports whether the report is for shared stock charged to the
// in-app shared department: no site department, and either the General pool
// (stock_department "") or an older warehouse (no stock_department field)
// naming no department.
func (l LowStock) usesSharedDept() bool {
	if strings.TrimSpace(l.FacilityDepartment) != "" {
		return false
	}
	if l.HasStockDepartment {
		return strings.TrimSpace(l.StockDepartment) == ""
	}
	return strings.TrimSpace(l.Department) == ""
}

// ChargedDept is the department a restock is charged to.
//  1. A site report naming facility_department: that.
//  2. A department-stock report (stock_department set), or an older
//     warehouse's report that names a department: the report's department,
//     else envDept (PROCUREMENT_LOW_STOCK_DEPT).
//  3. Shared stock (General pool, no site department): the in-app setting
//     sharedDept when set, else the report's department (the warehouse's
//     guess), else envDept.
//
// sharedDept is only read for case 3; pass "" otherwise.
func (l LowStock) ChargedDept(sharedDept, envDept string) string {
	first := func(vals ...string) string {
		for _, v := range vals {
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
		return ""
	}
	if fd := strings.TrimSpace(l.FacilityDepartment); fd != "" {
		return fd
	}
	if l.usesSharedDept() {
		return first(sharedDept, l.Department, envDept)
	}
	return first(l.Department, envDept)
}

// lowStockSharedDept reads the shared-stock department from the app settings,
// cached for a short while. An unreadable or malformed setting counts as unset
// (and is logged), so the warehouse's guess and the environment still apply.
func (p *Procurement) lowStockSharedDept(ctx context.Context) string {
	p.lsMu.Lock()
	if !p.lsAt.IsZero() && time.Since(p.lsAt) < lowStockSharedDeptTTL {
		v := p.lsDept
		p.lsMu.Unlock()
		return v
	}
	p.lsMu.Unlock()

	s, err := p.GetAppSetting(ctx, LowStockSharedDeptSetting)
	if err != nil {
		log.Printf("procurement: low stock: cannot read setting %s, using the warehouse's department or PROCUREMENT_LOW_STOCK_DEPT: %v", LowStockSharedDeptSetting, err)
		return ""
	}
	v := ""
	if len(s.Value) > 0 {
		if err := json.Unmarshal(s.Value, &v); err != nil {
			log.Printf("procurement: low stock: setting %s is not a text value, ignored", LowStockSharedDeptSetting)
			v = ""
		}
	}
	v = strings.TrimSpace(v)
	p.lsMu.Lock()
	p.lsDept, p.lsAt = v, time.Now()
	p.lsMu.Unlock()
	return v
}

// RestockQty is how much to ask for: the warehouse's reorder quantity, else up
// to the maximum level, else back up to the minimum. Zero means nothing to buy.
// A missing maximum (0) falls through to the minimum.
func (l LowStock) RestockQty() float64 {
	if l.ReorderQty > 0 {
		return l.ReorderQty
	}
	if l.MaxQty > l.Qty {
		return l.MaxQty - l.Qty
	}
	if l.MinQty > l.Qty {
		return l.MinQty - l.Qty
	}
	return 0
}

// lowStockMonth is the month a restock counts against, in the platform's
// business timezone (Africa/Kampala), so the monthly limit turns over at
// local midnight, not 03:00.
func lowStockMonth(now time.Time) string { return now.In(BusinessLocation()).Format("2006-01") }

// lowStockDeptKey is how a charged department is compared: trimmed and
// case-insensitive, so "FLEET", "fleet " and "Fleet" are one department.
func lowStockDeptKey(dept string) string { return strings.ToLower(strings.TrimSpace(dept)) }

// lowStockRefPrefix is the origin_ref prefix of every restock requisition for
// one SKU charged to one department; the ref itself adds the month
// (lowstock:<sku>:<dept key>:<YYYY-MM>). The unique (origin_system,
// origin_ref) index then allows at most one per SKU, department and month.
// Used only when the warehouse does not name the stock pool (older
// warehouses); the parts are not escaped, to keep matching the refs already
// stored.
func lowStockRefPrefix(sku, deptKey string) string { return "lowstock:" + sku + ":" + deptKey + ":" }

// lowStockLegacyRefPrefix is the per-SKU prefix refs carried before restocks
// were split by department (lowstock:<sku>:<YYYY-MM>). Such rows still count,
// matched on their dept column, so the switch raises no duplicates.
func lowStockLegacyRefPrefix(sku string) string { return "lowstock:" + sku + ":" }

// lowStockPoolSKUPrefix is the origin_ref prefix of every restock keyed on the
// stock pool for one SKU: lowstock-pool:<sku>:<pool>:<YYYY-MM>. The separate
// "lowstock-pool:" prefix keeps these refs apart from the charged-department
// refs above. Each part is query-escaped, so a ":" inside a SKU or department
// code becomes %3A and cannot shift the parts.
func lowStockPoolSKUPrefix(sku string) string { return "lowstock-pool:" + url.QueryEscape(sku) + ":" }

// lowStockGeneralPool stands for the General pool (stock_department ""). It
// holds a "*", which query-escaping never leaves in a department code, so no
// department (not even one called "general") can share it.
const lowStockGeneralPool = "*general"

// lowStockPoolKey is how a stock pool is compared: trimmed, case-insensitive,
// escaped; "" is the General pool.
func lowStockPoolKey(pool string) string {
	k := strings.ToLower(strings.TrimSpace(pool))
	if k == "" {
		return lowStockGeneralPool
	}
	return url.QueryEscape(k)
}

// lowStockPoolRefPrefix is the origin_ref prefix of the restocks of one SKU
// from one stock pool; the ref adds the month.
func lowStockPoolRefPrefix(sku, pool string) string {
	return lowStockPoolSKUPrefix(sku) + lowStockPoolKey(pool) + ":"
}

// lowStockFacilityKey is how a site code is compared: trimmed,
// case-insensitive, escaped (so a ":" cannot shift the parts of the ref).
func lowStockFacilityKey(code string) string {
	return url.QueryEscape(strings.ToLower(strings.TrimSpace(code)))
}

// lowStockSiteRefPrefix is the origin_ref prefix of the restocks of one SKU
// from one stock pool at one site: lowstock-pool:<sku>:<pool>:<site>:<YYYY-MM>.
// With no site it is the central-pool prefix, exactly as before sites existed.
// Matching a prefix alone cannot tell the two forms apart, so every check
// also requires what follows the prefix to be a bare month.
func lowStockSiteRefPrefix(sku, pool, facilityCode string) string {
	if strings.TrimSpace(facilityCode) == "" {
		return lowStockPoolRefPrefix(sku, pool)
	}
	return lowStockPoolRefPrefix(sku, pool) + lowStockFacilityKey(facilityCode) + ":"
}

// openReqStatus is the SQL test for a requisition still in flight.
const openReqStatus = `lower(status) IN ('draft', 'pending approval', 'approved', 'ordered')`

// RaiseLowStockRequisition turns a low-stock report into a "Pending Approval"
// restock requisition charged to the item's using department (fallbackDept
// when the warehouse names none). It raises nothing while an earlier restock
// requisition for the same shortage is still open (draft, pending approval,
// approved or ordered), so a job that runs every day asks once, not daily, and
// at most one per shortage each month (months in Africa/Kampala time).
// created is false when nothing was raised.
//
// What counts as "the same shortage" depends on the warehouse:
//   - It names the stock pool (stock_department, "" = General): restocks are
//     keyed on (SKU, stock pool). The charged department, which the warehouse
//     may infer from recent issues and which can change mid-month, does not
//     split them. Restocks keyed the older way (by charged department) for the
//     same SKU still count while open or when raised this month, whatever
//     department they were charged to, since their pool is unknown: the
//     switch-over raises no duplicates, at worst it waits for those to close.
//   - It does not (older warehouse): restocks are keyed on (SKU, charged
//     department), as before. Open restocks keyed on the stock pool for the
//     same SKU also count, so rolling the warehouse back raises no duplicates.
//     An open restock raised with no department also counts once one is
//     named: it is the same shortage, and refreshOpenLowStock fills it in.
func (p *Procurement) RaiseLowStockRequisition(ctx context.Context, l LowStock, fallbackDept, eventID string, now time.Time) (row *models.Requisition, created bool, err error) {
	if l.SKU == "" {
		return nil, false, nil
	}
	qty := l.RestockQty()
	if !(qty > 0) {
		return nil, false, nil
	}
	shared := ""
	if l.usesSharedDept() {
		shared = p.lowStockSharedDept(ctx)
	}
	dept := l.ChargedDept(shared, fallbackDept)
	facility := strings.TrimSpace(l.FacilityCode)
	month := lowStockMonth(now)
	var prefix string
	var seen bool
	if l.HasStockDepartment || facility != "" {
		prefix = lowStockSiteRefPrefix(l.SKU, l.StockDepartment, facility)
		err = p.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM requisitions
			WHERE origin_system = $1
			  AND (
			    (left(origin_ref, length($2)) = $2
			      AND substr(origin_ref, length($2) + 1) ~ '^[0-9]{4}-[0-9]{2}$'
			      AND (`+openReqStatus+` OR origin_ref = $2 || $3::text))
			    OR (NOT $5::bool AND substr(origin_ref, length(origin_ref) - 6) ~ '^[0-9]{4}-[0-9]{2}$'
			      AND origin_ref IN (
			        'lowstock:' || $4::text || ':' || substr(origin_ref, length(origin_ref) - 6),
			        'lowstock:' || $4::text || ':' || lower(btrim(dept)) || ':' || substr(origin_ref, length(origin_ref) - 6))
			      AND (`+openReqStatus+` OR substr(origin_ref, length(origin_ref) - 6) = $3))
			  ))`,
			OriginWarehouse, prefix, month, l.SKU, facility != "",
		).Scan(&seen)
	} else {
		deptKey := lowStockDeptKey(dept)
		prefix = lowStockRefPrefix(l.SKU, deptKey)
		err = p.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM requisitions
			WHERE origin_system = $1
			  AND (
			    (left(origin_ref, length($2)) = $2 AND `+openReqStatus+`)
			    OR (left(origin_ref, length($3)) = $3
			      AND substr(origin_ref, length($3) + 1) ~ '^[0-9]{4}-[0-9]{2}$'
			      AND lower(btrim(dept)) = $4
			      AND (`+openReqStatus+` OR origin_ref = $3 || $5))
			    OR (left(origin_ref, length($6)) = $6 AND `+openReqStatus+`)
			    OR (left(origin_ref, length($7)) = $7 AND `+openReqStatus+`)
			  ))`,
			OriginWarehouse, prefix, lowStockLegacyRefPrefix(l.SKU), deptKey, month, lowStockPoolSKUPrefix(l.SKU),
			// A request still open from before the item had a using department is
			// the same shortage: refresh fills its department in. Without this the
			// first scan after a department is set raised a second request
			// (13 pairs in production on 25 Dec).
			lowStockRefPrefix(l.SKU, ""),
		).Scan(&seen)
	}
	if err != nil {
		return nil, false, err
	}
	if seen {
		// Already asked: fill in what the open request was raised without.
		scope := ""
		if facility != "" {
			scope = prefix
		}
		if err := p.refreshOpenLowStock(ctx, l.SKU, dept, scope); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}

	budgetID := ""
	if dept != "" {
		budgetID, err = p.ResolveBudgetForDept(ctx, dept)
		if errors.Is(err, ErrNoBudget) {
			budgetID, err = "", nil
		}
		if err != nil {
			return nil, false, err
		}
	}

	// Price the line from procurement's own catalogue when it knows the SKU.
	var itemID string
	var lastPrice float64
	err = p.pool.QueryRow(ctx, `
		SELECT id::text, last_price::float8 FROM items WHERE lower(sku) = lower($1) ORDER BY id LIMIT 1`, l.SKU,
	).Scan(&itemID, &lastPrice)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}

	name := l.Name
	if name == "" {
		name = l.SKU
	}
	label := name
	if !strings.EqualFold(name, l.SKU) {
		label = fmt.Sprintf("%s (%s)", name, l.SKU)
	}
	unit := ""
	if l.UOM != "" {
		unit = " " + l.UOM
	}
	why := fmt.Sprintf("Stock of %s is at %s%s, below its minimum of %s%s", label, fmtQty(l.Qty), unit, fmtQty(l.MinQty), unit)
	if l.BinCode != "" {
		why += " (bin " + l.BinCode + ")"
	}
	if l.HasStockDepartment {
		if pool := strings.TrimSpace(l.StockDepartment); pool != "" {
			why += " in the " + pool + " stock"
		} else {
			why += " in General stock"
		}
	}
	if site := strings.TrimSpace(l.FacilityName); site != "" {
		why += " at " + site
	} else if facility != "" {
		why += " at " + facility
	}
	why += ". Raised automatically by the warehouse low-stock check."
	if strings.TrimSpace(l.Department) == "" && dept != "" {
		why += " The warehouse named no using department, so it is charged to " + dept + "."
	}
	priority := "Medium"
	if l.Qty <= 0 {
		priority = "High"
	}

	row, err = p.CreateInboundRequest(ctx, InboundRequest{
		OriginSystem:  OriginWarehouse,
		OriginRef:     prefix + month,
		Title:         "Restock " + label,
		Dept:          dept,
		Requester:     "Warehouse low-stock check",
		Priority:      priority,
		BudgetID:      budgetID,
		Justification: why,
		SourceEventID: eventID,
		Total:         math.Round(qty*lastPrice*100) / 100,
		Lines: []RequisitionLineInput{{
			ItemID: itemID, Description: name, Qty: qty, UOM: l.UOM, EstUnitPrice: lastPrice,
		}},
	})
	if errors.Is(err, ErrProcurementRequestExists) {
		// This month's restock for the same shortage was raised and has since closed.
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return row, true, nil
}

// refreshOpenLowStock updates the open restock requests for sku that the
// warehouse check raised itself and nobody has acted on yet: Pending Approval,
// not on a desk chain, no signature, no budget reserved. Requests raised while
// the item had no using department, no budget or no price stay that way
// otherwise, because the check asks only once per shortage.
//
//   - a blank department becomes dept (when the warehouse now names one);
//   - a request with a department and no budget gets the department's budget;
//   - lines at price 0 take the catalogue's last price, and the total follows.
//
// Approved or signed requests are never touched.
//
// siteRefPrefix scopes the refresh to one site's requests (the exact
// lowstock-pool:<sku>:<pool>:<site>: prefix); "" refreshes the central ones
// (older and pool refs) and never touches a site's request, whose department
// is the site's own.
func (p *Procurement) refreshOpenLowStock(ctx context.Context, sku, dept, siteRefPrefix string) error {
	dept = strings.TrimSpace(dept)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT r.id::text, COALESCE(btrim(r.dept), ''), COALESCE(r.budget_id::text, '')
		FROM requisitions r
		WHERE r.origin_system = $1
		  AND (
		    ($4 <> '' AND left(r.origin_ref, length($4)) = $4
		      AND substr(r.origin_ref, length($4) + 1) ~ '^[0-9]{4}-[0-9]{2}$')
		    OR ($4 = '' AND (left(r.origin_ref, length($2)) = $2
		      OR (left(r.origin_ref, length($3)) = $3
		        AND r.origin_ref ~ '^lowstock-pool:[^:]*:[^:]*:[0-9]{4}-[0-9]{2}$'))))
		  AND lower(btrim(r.status)) = 'pending approval'
		  AND NOT COALESCE(r.budget_committed, FALSE)
		  AND NOT EXISTS (SELECT 1 FROM requisition_approval_state s WHERE s.requisition_id = r.id)
		  AND NOT EXISTS (SELECT 1 FROM requisition_approvals a WHERE a.requisition_id = r.id)
		FOR UPDATE OF r`,
		OriginWarehouse, lowStockLegacyRefPrefix(sku), lowStockPoolSKUPrefix(sku), siteRefPrefix)
	if err != nil {
		return err
	}
	type open struct{ id, dept, budget string }
	var list []open
	for rows.Next() {
		var o open
		if err := rows.Scan(&o.id, &o.dept, &o.budget); err != nil {
			rows.Close()
			return err
		}
		list = append(list, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}

	var itemID string
	var lastPrice float64
	if err := tx.QueryRow(ctx, `SELECT id::text, last_price::float8 FROM items WHERE lower(sku) = lower($1) ORDER BY id LIMIT 1`, sku).
		Scan(&itemID, &lastPrice); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	for _, o := range list {
		changed := false
		if o.dept == "" && dept != "" {
			if _, err := tx.Exec(ctx, `UPDATE requisitions SET dept = $2 WHERE id::text = $1`, o.id, dept); err != nil {
				return err
			}
			o.dept = dept
			changed = true
		}
		if o.budget == "" && o.dept != "" {
			budgetID, err := p.ResolveBudgetForDept(ctx, o.dept)
			if err != nil && !errors.Is(err, ErrNoBudget) {
				return err
			}
			if budgetID != "" {
				if _, err := tx.Exec(ctx, `UPDATE requisitions SET budget_id = $2 WHERE id::text = $1`, o.id, budgetID); err != nil {
					return err
				}
				changed = true
			}
		}
		if lastPrice > 0 {
			tag, err := tx.Exec(ctx, `
				UPDATE requisition_lines SET est_unit_price = $2
				WHERE requisition_id::text = $1 AND est_unit_price = 0
				  AND (item_id IS NULL OR item_id::text = $3)`, o.id, lastPrice, itemID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				if _, err := tx.Exec(ctx, `
					UPDATE requisitions SET total = COALESCE((
						SELECT round(sum(qty * est_unit_price), 2) FROM requisition_lines WHERE requisition_id = requisitions.id), 0)
					WHERE id::text = $1`, o.id); err != nil {
					return err
				}
				changed = true
			}
		}
		if changed {
			if err := p.auditTx(ctx, tx, "Warehouse low-stock check", "requisition.refreshed", o.id,
				"Open restock request filled in from the latest department, budget and price"); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

func fmtQty(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
