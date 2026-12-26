// Package uom is the one unit-of-measure rule every IAG service uses.
//
// Finance owns the unit catalogue (finance.units) and each stock item's
// alternate units (finance.stock_item_units). This package holds only the
// arithmetic, so every service converts the same way:
//
//   - a Catalogue lists units, each in a Family (mass, volume, count, ...),
//     with a factor to the family's reference unit (kg, L, pc, ...);
//   - an Item is a stock item's base unit plus its listed alternate units
//     (1 bag = 60 kg, 1 drum = 208 L);
//   - Resolve turns "what the user typed" (3 bag) into the base quantity
//     (180 kg) and the factor used.
//
// Conversion only ever happens within a family, or through an item's own
// listed units. Packaging units (bag, carton, drum) have no fixed size: an
// item must list them with its own factor, because a bag of coffee and a bag
// of fertiliser weigh different amounts. Nothing is ever assumed to be 1:1.
//
// See docs/planning/UNITS_OF_MEASURE_PLAN.md (monorepo).
package uom

import (
	"sort"
	"strings"
)

// Family groups units that convert into each other.
type Family string

const (
	Mass        Family = "mass"
	Volume      Family = "volume"
	Count       Family = "count"
	Length      Family = "length"
	Area        Family = "area"
	Time        Family = "time"
	Temperature Family = "temperature"
	Ratio       Family = "ratio"
	Energy      Family = "energy"
	Packaging   Family = "packaging"
	Other       Family = "other"
)

// Families lists every family, in display order.
var Families = []Family{Mass, Volume, Count, Packaging, Length, Area, Time, Temperature, Ratio, Energy, Other}

// ValidFamily reports whether f is a known family.
func ValidFamily(f Family) bool {
	for _, x := range Families {
		if x == f {
			return true
		}
	}
	return false
}

// Unit is one entry of the catalogue.
type Unit struct {
	// Code is the short code stored on every record: kg, g, t, pc, bag, L.
	// Lookups ignore case; codes are unique regardless of case.
	Code   string `json:"code"`
	Name   string `json:"name"`
	Symbol string `json:"symbol"`
	Family Family `json:"family"`
	// ToRef is how many of the family's reference unit one of this unit is
	// (g → 0.001 kg). Zero for packaging, temperature and other units, which
	// have no fixed factor.
	ToRef float64 `json:"to_ref"`
	// Decimals is how many decimal places a quantity in this unit may have
	// (pc 0, kg 3).
	Decimals int    `json:"decimals"`
	ISOCode  string `json:"iso_code"`
	UCUMCode string `json:"ucum_code"`
	Active   bool   `json:"active"`
}

// Convertible reports whether the unit has a fixed factor within its family.
func (u Unit) Convertible() bool { return u.ToRef > 0 }

// Catalogue is a read-only set of units and aliases. Build one with
// NewCatalogue (from finance's GET /v1/units) or use Default().
type Catalogue struct {
	units   map[string]Unit   // lower(code) → unit
	aliases map[string]string // lower(alias) → code
}

// NewCatalogue builds a catalogue. Aliases map old free-text labels to codes
// (KG → kg, ltr → L); an alias pointing at an unknown code is dropped.
func NewCatalogue(units []Unit, aliases map[string]string) *Catalogue {
	c := &Catalogue{units: map[string]Unit{}, aliases: map[string]string{}}
	for _, u := range units {
		u.Code = strings.TrimSpace(u.Code)
		if u.Code == "" {
			continue
		}
		c.units[strings.ToLower(u.Code)] = u
	}
	for a, code := range aliases {
		if u, ok := c.units[strings.ToLower(strings.TrimSpace(code))]; ok {
			c.aliases[strings.ToLower(strings.TrimSpace(a))] = u.Code
		}
	}
	return c
}

// Units returns every unit, active or not, sorted by family then factor.
func (c *Catalogue) Units() []Unit {
	out := make([]Unit, 0, len(c.units))
	for _, u := range c.units {
		out = append(out, u)
	}
	order := map[Family]int{}
	for i, f := range Families {
		order[f] = i
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Family != b.Family {
			return order[a.Family] < order[b.Family]
		}
		if a.ToRef != b.ToRef {
			return a.ToRef < b.ToRef
		}
		return a.Code < b.Code
	})
	return out
}

// Aliases returns a copy of the alias map (lower-case alias → code).
func (c *Catalogue) Aliases() map[string]string {
	out := make(map[string]string, len(c.aliases))
	for k, v := range c.aliases {
		out[k] = v
	}
	return out
}

// Lookup finds a unit by code or alias, ignoring case and surrounding space.
// Retired units are still found (old records keep them); callers that create
// new records should also check Active.
func (c *Catalogue) Lookup(s string) (Unit, bool) {
	k := strings.ToLower(strings.TrimSpace(s))
	if k == "" {
		return Unit{}, false
	}
	if u, ok := c.units[k]; ok {
		return u, true
	}
	if code, ok := c.aliases[k]; ok {
		u, ok := c.units[strings.ToLower(code)]
		return u, ok
	}
	return Unit{}, false
}

// Canonical returns the catalogue code for a label ("KGS" → "kg"), or false
// when the label is not a known unit or alias.
func (c *Catalogue) Canonical(s string) (string, bool) {
	u, ok := c.Lookup(s)
	if !ok {
		return "", false
	}
	return u.Code, true
}

// Same reports whether two labels name the same unit ("KG" and "kgs" do).
// Labels that are not in the catalogue are compared ignoring case.
func (c *Catalogue) Same(a, b string) bool {
	ua, oka := c.Lookup(a)
	ub, okb := c.Lookup(b)
	if oka && okb {
		return ua.Code == ub.Code
	}
	if oka != okb {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) && strings.TrimSpace(a) != ""
}
