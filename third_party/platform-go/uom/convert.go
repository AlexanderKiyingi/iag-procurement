package uom

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// Purpose says what a quantity is for. An item's alternate unit may be limited
// to some purposes (bought by the bag, issued by the kg).
type Purpose string

const (
	AnyPurpose Purpose = ""
	Purchase   Purpose = "purchase"
	Sales      Purpose = "sales"
	Issue      Purpose = "issue"
	Production Purpose = "production"
)

// Purposes lists the purposes an item unit can carry.
var Purposes = []Purpose{Purchase, Sales, Issue, Production}

// ValidPurpose reports whether p is one of Purposes.
func ValidPurpose(p Purpose) bool {
	for _, x := range Purposes {
		if x == p {
			return true
		}
	}
	return false
}

// ItemUnit is one alternate unit of a stock item, as finance sends it in
// finance.stock_item.* events and GET /v1/stock-items/{code}/units.
type ItemUnit struct {
	Code string `json:"code"`
	// Factor is base units per one of this unit (1 bag = 60 kg → 60).
	Factor float64 `json:"factor"`
	// Purposes limits where the unit may be used; empty means everywhere.
	Purposes []Purpose `json:"purposes"`
	// Defaults are the purposes this unit is the default for.
	Defaults []Purpose `json:"defaults"`
}

func (u ItemUnit) allows(p Purpose) bool {
	if p == AnyPurpose || len(u.Purposes) == 0 {
		return true
	}
	for _, x := range u.Purposes {
		if x == p {
			return true
		}
	}
	return false
}

func (u ItemUnit) isDefault(p Purpose) bool {
	for _, x := range u.Defaults {
		if x == p {
			return true
		}
	}
	return false
}

// Item is a stock item's unit setup: one base unit, plus listed alternates.
type Item struct {
	Base  string     `json:"base"`
	Units []ItemUnit `json:"units"`
}

// Errors. Every one is a caller mistake (a 400), never a server fault.
var (
	ErrUnknownUnit       = errors.New("unknown unit")
	ErrIncompatibleUnit  = errors.New("unit does not convert to the item's base unit")
	ErrPackSizeMissing   = errors.New("packaging unit has no size for this item")
	ErrPurposeNotAllowed = errors.New("unit is not allowed for this purpose")
	ErrTooManyDecimals   = errors.New("quantity has more decimal places than the unit allows")
	ErrRetiredUnit       = errors.New("unit is retired")
)

// Error carries the reason (one of the Err values) and a sentence for users.
type Error struct {
	Reason error
	Msg    string
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Reason }

func fail(reason error, format string, a ...any) error {
	return &Error{Reason: reason, Msg: fmt.Sprintf(format, a...)}
}

// IsUnitError reports whether err came from this package's checks.
func IsUnitError(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

// Conversion is what Resolve returns: what was typed, and what it means in
// the item's base unit. Store all of it on a document line.
type Conversion struct {
	EnteredQty  float64 `json:"entered_qty"`
	EnteredUnit string  `json:"entered_uom"`
	Factor      float64 `json:"uom_factor"`
	BaseQty     float64 `json:"qty"`
	BaseUnit    string  `json:"uom"`
	// Defaulted is true when no unit was given and the base unit was assumed.
	Defaulted bool `json:"-"`
}

// Resolve interprets qty in unit for an item, in this order:
//
//  1. no unit: the base unit (Defaulted is set, so callers can warn);
//  2. the base unit itself (factor 1);
//  3. one of the item's listed units (its factor; refused if the unit is
//     limited to other purposes);
//  4. a catalogue unit of the base unit's family (g or t for a kg item);
//  5. anything else is refused. Never assumed to be 1:1.
//
// Labels are matched through the catalogue, so "KGS" means kg. A base unit or
// listed unit that is not in the catalogue (legacy free text such as "bags")
// still matches itself, ignoring case, but cannot convert by family.
//
// The entered quantity must fit the entered unit's decimal places (no 2.5 pc).
// BaseQty is not rounded to storage precision: use RoundFor when storing.
func (c *Catalogue) Resolve(it Item, qty float64, unit string, p Purpose) (Conversion, error) {
	base := strings.TrimSpace(it.Base)
	baseCode := base
	if code, ok := c.Canonical(base); ok {
		baseCode = code
	}
	entered := strings.TrimSpace(unit)
	conv := Conversion{EnteredQty: qty, Factor: 1, BaseQty: qty, BaseUnit: baseCode}

	if entered == "" {
		conv.EnteredUnit = baseCode
		conv.Defaulted = true
		return conv, c.checkDecimals(qty, baseCode)
	}
	enteredCode := entered
	eu, known := c.Lookup(entered)
	if known {
		enteredCode = eu.Code
	}
	conv.EnteredUnit = enteredCode

	if c.Same(entered, base) {
		return conv, c.checkDecimals(qty, enteredCode)
	}
	for _, iu := range it.Units {
		if !c.Same(iu.Code, entered) {
			continue
		}
		if !iu.allows(p) {
			return Conversion{}, fail(ErrPurposeNotAllowed, "unit %s is not allowed for %s on this item", enteredCode, p)
		}
		if iu.Factor <= 0 {
			return Conversion{}, fail(ErrPackSizeMissing, "unit %s has no size set for this item", enteredCode)
		}
		if err := c.checkDecimals(qty, enteredCode); err != nil {
			return Conversion{}, err
		}
		conv.Factor = iu.Factor
		conv.BaseQty = clean(qty * iu.Factor)
		return conv, nil
	}
	if !known {
		return Conversion{}, fail(ErrUnknownUnit, "%q is not a known unit", entered)
	}
	bu, baseKnown := c.Lookup(base)
	if eu.Family == Packaging {
		return Conversion{}, fail(ErrPackSizeMissing, "how many %s is one %s? Set the size of a %s on this item first", baseCode, eu.Code, eu.Code)
	}
	if !baseKnown || bu.Family != eu.Family || !bu.Convertible() || !eu.Convertible() {
		return Conversion{}, fail(ErrIncompatibleUnit, "%s cannot be converted to %s", eu.Code, baseCode)
	}
	if err := c.checkDecimals(qty, enteredCode); err != nil {
		return Conversion{}, err
	}
	conv.Factor = clean(eu.ToRef / bu.ToRef)
	conv.BaseQty = clean(qty * eu.ToRef / bu.ToRef)
	return conv, nil
}

// FromBase converts a base-unit quantity into another unit the item accepts
// (for "show in" switches and printing). It is Resolve run backwards.
func (c *Catalogue) FromBase(it Item, baseQty float64, unit string) (float64, error) {
	conv, err := c.Resolve(it, 1, unit, AnyPurpose)
	if err != nil {
		return 0, err
	}
	return clean(baseQty / conv.Factor), nil
}

// DefaultUnit is the item's default unit for a purpose, or its base unit.
func (it Item) DefaultUnit(p Purpose) string {
	for _, u := range it.Units {
		if u.isDefault(p) {
			return u.Code
		}
	}
	return it.Base
}

// Accepted lists the units an item takes for a purpose: the base unit, its
// listed units (allowed for p), and catalogue units of the base family.
func (c *Catalogue) Accepted(it Item, p Purpose) []string {
	seen := map[string]bool{}
	var out []string
	add := func(code string) {
		k := strings.ToLower(code)
		if code == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, code)
	}
	base := it.Base
	if code, ok := c.Canonical(base); ok {
		base = code
	}
	add(base)
	for _, u := range it.Units {
		if u.allows(p) && u.Factor > 0 {
			code := u.Code
			if cc, ok := c.Canonical(code); ok {
				code = cc
			}
			add(code)
		}
	}
	if bu, ok := c.Lookup(base); ok && bu.Convertible() {
		for _, u := range c.Units() {
			if u.Family == bu.Family && u.Convertible() && u.Active {
				add(u.Code)
			}
		}
	}
	return out
}

// ConvertValue converts a measured value (a reading, not a stock quantity)
// between two catalogue units of the same family: g → kg, fraction → %,
// °F → °C. Units with no conversion (pH, Agtron) convert only to themselves.
func (c *Catalogue) ConvertValue(v float64, from, to string) (float64, error) {
	fu, okf := c.Lookup(from)
	tu, okt := c.Lookup(to)
	if !okf {
		return 0, fail(ErrUnknownUnit, "%q is not a known unit", from)
	}
	if !okt {
		return 0, fail(ErrUnknownUnit, "%q is not a known unit", to)
	}
	if fu.Code == tu.Code {
		return v, nil
	}
	if fu.Family != tu.Family {
		return 0, fail(ErrIncompatibleUnit, "%s cannot be converted to %s", fu.Code, tu.Code)
	}
	if fu.Family == Temperature {
		return clean(fromKelvin(toKelvin(v, fu.Code), tu.Code)), nil
	}
	if !fu.Convertible() || !tu.Convertible() {
		return 0, fail(ErrIncompatibleUnit, "%s cannot be converted to %s", fu.Code, tu.Code)
	}
	return clean(v * fu.ToRef / tu.ToRef), nil
}

func toKelvin(v float64, code string) float64 {
	switch code {
	case "degC":
		return v + 273.15
	case "degF":
		return (v-32)*5/9 + 273.15
	default:
		return v
	}
}

func fromKelvin(k float64, code string) float64 {
	switch code {
	case "degC":
		return k - 273.15
	case "degF":
		return (k-273.15)*9/5 + 32
	default:
		return k
	}
}

// Decimals is the number of decimal places a unit allows; 3 for a label the
// catalogue does not know (the services' numeric(18,3) columns).
func (c *Catalogue) Decimals(unit string) int {
	if u, ok := c.Lookup(unit); ok {
		return u.Decimals
	}
	return 3
}

// RoundFor rounds q to the unit's decimal places (half away from zero).
func (c *Catalogue) RoundFor(q float64, unit string) float64 {
	return Round(q, c.Decimals(unit))
}

// Round rounds to d decimal places, half away from zero.
func Round(q float64, d int) float64 {
	p := math.Pow(10, float64(d))
	return math.Round(q*p) / p
}

func (c *Catalogue) checkDecimals(q float64, unit string) error {
	d := c.Decimals(unit)
	if math.Abs(Round(q, d)-q) > 1e-9*math.Max(1, math.Abs(q)) {
		if d == 0 {
			return fail(ErrTooManyDecimals, "a quantity in %s must be a whole number (got %v)", unit, q)
		}
		return fail(ErrTooManyDecimals, "a quantity in %s may have at most %d decimal places (got %v)", unit, d, q)
	}
	return nil
}

// clean removes float noise (0.1*3 = 0.30000000000000004) by rounding to
// nine decimal places, far finer than any stored quantity.
func clean(v float64) float64 { return Round(v, 9) }
