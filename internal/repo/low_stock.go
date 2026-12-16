package repo

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	Department string
	Qty        float64
	MinQty     float64
	MaxQty     float64
	ReorderQty float64
}

// ParseLowStock reads a warehouse.stock.below_minimum payload. Numbers may come
// as JSON numbers or as decimal strings.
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
	return LowStock{
		SKU: str("sku"), Name: str("name"), UOM: str("uom"), BinCode: str("bin_code"),
		Department: str("department"),
		Qty:        num("qty"), MinQty: num("min_qty"), MaxQty: num("max_qty"), ReorderQty: num("reorder_qty"),
	}
}

// RestockQty is how much to ask for: the warehouse's reorder quantity, else up
// to the maximum level, else back up to the minimum. Zero means nothing to buy.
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

// lowStockRefPrefix is the origin_ref prefix of every restock requisition for
// one SKU; the ref itself adds the month (lowstock:<sku>:<YYYY-MM>).
func lowStockRefPrefix(sku string) string { return "lowstock:" + sku + ":" }

// RaiseLowStockRequisition turns a low-stock report into a "Pending Approval"
// restock requisition charged to the item's using department (fallbackDept
// when the warehouse names none). It raises nothing while an earlier restock
// requisition for the same SKU is still open (draft, pending approval,
// approved or ordered), so a job that runs every day asks once, not daily.
// created is false when nothing was raised.
func (p *Procurement) RaiseLowStockRequisition(ctx context.Context, l LowStock, fallbackDept, eventID string, now time.Time) (row *models.Requisition, created bool, err error) {
	if l.SKU == "" {
		return nil, false, nil
	}
	qty := l.RestockQty()
	if !(qty > 0) {
		return nil, false, nil
	}
	prefix := lowStockRefPrefix(l.SKU)
	var open bool
	if err := p.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM requisitions
			WHERE origin_system = $1 AND left(origin_ref, length($2)) = $2
			  AND lower(status) IN ('draft', 'pending approval', 'approved', 'ordered'))`,
		OriginWarehouse, prefix,
	).Scan(&open); err != nil {
		return nil, false, err
	}
	if open {
		return nil, false, nil
	}

	dept := l.Department
	if dept == "" {
		dept = strings.TrimSpace(fallbackDept)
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
	why += ". Raised automatically by the warehouse low-stock check."
	if l.Department == "" && dept != "" {
		why += " The warehouse named no using department, so it is charged to " + dept + "."
	}
	priority := "Medium"
	if l.Qty <= 0 {
		priority = "High"
	}

	row, err = p.CreateInboundRequest(ctx, InboundRequest{
		OriginSystem:  OriginWarehouse,
		OriginRef:     prefix + now.UTC().Format("2006-01"),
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
		// This month's restock for the SKU was raised and has since closed.
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return row, true, nil
}

func fmtQty(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
