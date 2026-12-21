package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// Units of measure (docs/planning/UNITS_OF_MEASURE_PLAN.md, phase 4).
//
// Finance owns an item's base unit and its alternate units; procurement keeps
// a copy on items.units (from finance.stock_item.* events) and converts what a
// buyer types into the base unit. A line that names an item stores qty and
// price in the BASE unit, and the entered figures beside them.

var uomStrict atomic.Bool

// SetUOMStrict switches strict mode (UOM_STRICT). Off, a unit that does not
// convert is accepted at factor 1 and logged; on, it is refused.
func SetUOMStrict(on bool) { uomStrict.Store(on) }

// LineUnits is a line's quantity and price as typed and in the base unit.
type LineUnits struct {
	EnteredQty   float64
	EnteredUOM   string
	Factor       float64 // base units per one entered unit
	BaseQty      float64
	BaseUOM      string
	EnteredPrice float64
	BasePrice    float64 // price per base unit
}

// canonicalUnit is the catalogue code for a label (KGS → kg); an unknown
// label is returned trimmed, as typed.
func canonicalUnit(label string) string {
	label = strings.TrimSpace(label)
	if c, ok := uom.Default().Canonical(label); ok {
		return c
	}
	return label
}

// ParseItemUnits reads the units list of a finance item event. present is
// false when the key is absent: stored units are then left alone.
func ParseItemUnits(data map[string]any) (units []uom.ItemUnit, present bool, err error) {
	raw, ok := data["units"]
	if !ok || raw == nil {
		return nil, false, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, true, err
	}
	if err := json.Unmarshal(b, &units); err != nil {
		return nil, true, fmt.Errorf("%w: units: %v", ErrInvalidArgument, err)
	}
	if units == nil {
		units = []uom.ItemUnit{}
	}
	return units, true, nil
}

// identityUnits is a line taken as typed, with no conversion.
func identityUnits(qty float64, unit, base string, price float64) LineUnits {
	u := canonicalUnit(unit)
	if u == "" {
		u = canonicalUnit(base)
	}
	return LineUnits{EnteredQty: qty, EnteredUOM: u, Factor: 1, BaseQty: qty, BaseUOM: canonicalUnit(base), EnteredPrice: price, BasePrice: price}
}

// ResolveItemLine converts qty (and the price per entered unit) of an item
// line into the item's base unit, for the given purpose.
//
//   - A blank unit means the base unit, so a client that sends back the base
//     quantity it was given is not read as bags.
//   - An item procurement does not follow (no finance link), or an item that
//     does not exist, is free text as before: factor 1, but a known label is
//     canonicalised.
//   - A unit that does not convert is refused when UOM_STRICT is on, and
//     accepted at factor 1 with a log line when it is off.
func ResolveItemLine(ctx context.Context, q querier, itemID string, qty float64, unit string, price float64, purpose uom.Purpose) (LineUnits, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return identityUnits(qty, unit, "", price), nil
	}
	var name, base string
	var followed bool
	var rawUnits []byte
	err := q.QueryRow(ctx, `SELECT name, uom, finance_item_id IS NOT NULL, units FROM items WHERE id::text = $1`, itemID).
		Scan(&name, &base, &followed, &rawUnits)
	if errors.Is(err, pgx.ErrNoRows) {
		return identityUnits(qty, unit, "", price), nil
	}
	if err != nil {
		return LineUnits{}, err
	}
	if !followed {
		return identityUnits(qty, unit, base, price), nil
	}
	var units []uom.ItemUnit
	if len(rawUnits) > 0 {
		if err := json.Unmarshal(rawUnits, &units); err != nil {
			log.Printf("procurement: item %q has unreadable units, using its base unit: %v", name, err)
			units = nil
		}
	}
	setup := uom.Item{Base: base, Units: units}
	conv, err := uom.Default().Resolve(setup, qty, unit, purpose)
	if err != nil && errors.Is(err, uom.ErrTooManyDecimals) && !uomStrict.Load() {
		// Only the decimal places are wrong (0.5 bag): keep the real factor
		// rather than falling back to 1, which would book 0.5 kg for 30 kg.
		if one, err1 := uom.Default().Resolve(setup, 1, unit, purpose); err1 == nil {
			log.Printf("procurement: UOM_STRICT off, accepting %v %q for item %q despite its decimal places", qty, unit, name)
			conv, err = one, nil
			conv.EnteredQty, conv.BaseQty = qty, uom.Round(qty*one.Factor, 9)
		}
	}
	if err != nil {
		if uomStrict.Load() {
			return LineUnits{}, fmt.Errorf("%w: %s: %s", ErrInvalidArgument, name, err.Error())
		}
		log.Printf("procurement: UOM_STRICT off, accepting %v %q for item %q at factor 1: %v", qty, unit, name, err)
		return identityUnits(qty, unit, base, price), nil
	}
	f := conv.Factor
	if f <= 0 {
		f = 1
	}
	return LineUnits{
		EnteredQty: conv.EnteredQty, EnteredUOM: conv.EnteredUnit, Factor: f,
		BaseQty: conv.BaseQty, BaseUOM: conv.BaseUnit,
		EnteredPrice: price, BasePrice: uom.Round(price/f, 9),
	}, nil
}

// ItemPurchaseUnit is the unit a buyer should see pre-filled for an item:
// the default purchase unit finance names, else the base unit.
func ItemPurchaseUnit(base string, units []uom.ItemUnit) string {
	return canonicalUnit(uom.Item{Base: base, Units: units}.DefaultUnit(uom.Purchase))
}

// setItemUnits fills an item's units and its purchase unit from the stored
// JSON. An item with no alternate units shows neither (the base unit is its
// uom).
func setItemUnits(it *models.Item, raw []byte) {
	var units []uom.ItemUnit
	if len(raw) == 0 || json.Unmarshal(raw, &units) != nil || len(units) == 0 {
		return
	}
	it.Units = units
	it.PurchaseUnit = ItemPurchaseUnit(it.UOM, units)
}
