package uom

import (
	"errors"
	"math"
	"testing"
)

var coffee = Item{Base: "kg", Units: []ItemUnit{
	{Code: "bag", Factor: 60, Purposes: []Purpose{Purchase, Issue, Sales}, Defaults: []Purpose{Purchase}},
	{Code: "pallet", Factor: 1200},
}}

var oil = Item{Base: "L", Units: []ItemUnit{
	{Code: "drum", Factor: 208, Defaults: []Purpose{Purchase}},
	{Code: "jerrycan", Factor: 20},
}}

var pads = Item{Base: "pc", Units: []ItemUnit{{Code: "box", Factor: 8}}}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestResolve(t *testing.T) {
	c := Default()
	cases := []struct {
		name   string
		it     Item
		qty    float64
		unit   string
		p      Purpose
		base   float64
		factor float64
		code   string
		err    error
	}{
		{"base unit", coffee, 600, "kg", Purchase, 600, 1, "kg", nil},
		{"base unit any case", coffee, 600, "KGS", Purchase, 600, 1, "kg", nil},
		{"no unit means base", coffee, 5, "", Issue, 5, 1, "kg", nil},
		{"bag to kg", coffee, 3, "bag", Purchase, 180, 60, "bag", nil},
		{"bags alias", coffee, 10, "Bags", Purchase, 600, 60, "bag", nil},
		{"tonnes by family", coffee, 2, "t", Sales, 2000, 1000, "t", nil},
		{"tonne alias", coffee, 2, "MT", Sales, 2000, 1000, "t", nil},
		{"grams by family", coffee, 250, "g", AnyPurpose, 0.25, 0.001, "g", nil},
		{"pallet any purpose", coffee, 1, "pallet", Production, 1200, 1200, "pallet", nil},
		{"bag not for production", coffee, 1, "bag", Production, 0, 0, "", ErrPurposeNotAllowed},
		{"carton has no size", coffee, 1, "carton", Purchase, 0, 0, "", ErrPackSizeMissing},
		{"litres are not mass", coffee, 1, "L", Purchase, 0, 0, "", ErrIncompatibleUnit},
		{"unknown label", coffee, 1, "bucket", Purchase, 0, 0, "", ErrUnknownUnit},
		{"mL top-up", oil, 500, "mL", Issue, 0.5, 0.001, "mL", nil},
		{"drum", oil, 2, "drum", Purchase, 416, 208, "drum", nil},
		{"gallons", oil, 1, "gal", Purchase, 3.785411784, 3.785411784, "gal", nil},
		{"pair by family", pads, 4, "pair", Issue, 8, 2, "pair", nil},
		{"box", pads, 2, "box", Issue, 16, 8, "box", nil},
		{"half a piece", pads, 2.5, "pc", Issue, 0, 0, "", ErrTooManyDecimals},
		{"half a bag", coffee, 0.5, "bag", Issue, 0, 0, "", ErrTooManyDecimals},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.Resolve(tc.it, tc.qty, tc.unit, tc.p)
			if tc.err != nil {
				if !errors.Is(err, tc.err) || !IsUnitError(err) {
					t.Fatalf("want %v, got %v (%+v)", tc.err, err, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !near(got.BaseQty, tc.base) || !near(got.Factor, tc.factor) || got.EnteredUnit != tc.code {
				t.Fatalf("got %+v, want base %v factor %v unit %s", got, tc.base, tc.factor, tc.code)
			}
		})
	}
}

func TestResolveLegacyBase(t *testing.T) {
	c := Default()
	// "crate" is not in the catalogue: it still matches itself, nothing else.
	it := Item{Base: "crate", Units: []ItemUnit{{Code: "bottle", Factor: 0.04166666667}}}
	if got, err := c.Resolve(it, 3, "CRATE", Issue); err != nil || got.BaseQty != 3 {
		t.Fatalf("legacy base: %+v %v", got, err)
	}
	if _, err := c.Resolve(it, 3, "kg", Issue); !errors.Is(err, ErrIncompatibleUnit) {
		t.Fatalf("legacy base must not convert by family, got %v", err)
	}
}

func TestDefaultedFlag(t *testing.T) {
	got, err := Default().Resolve(coffee, 1, "  ", Issue)
	if err != nil || !got.Defaulted || got.EnteredUnit != "kg" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestFromBase(t *testing.T) {
	c := Default()
	for unit, want := range map[string]float64{"kg": 1800, "t": 1.8, "bag": 30, "g": 1800000} {
		got, err := c.FromBase(coffee, 1800, unit)
		if err != nil || !near(got, want) {
			t.Fatalf("%s: got %v %v, want %v", unit, got, err, want)
		}
	}
}

func TestAcceptedAndDefault(t *testing.T) {
	c := Default()
	got := c.Accepted(coffee, Production)
	has := map[string]bool{}
	for _, u := range got {
		has[u] = true
	}
	for _, want := range []string{"kg", "g", "mg", "t", "pallet"} {
		if !has[want] {
			t.Fatalf("accepted for production %v lacks %s", got, want)
		}
	}
	if has["bag"] || has["L"] {
		t.Fatalf("accepted for production %v must not list bag or L", got)
	}
	if coffee.DefaultUnit(Purchase) != "bag" || coffee.DefaultUnit(Issue) != "kg" {
		t.Fatal("default units")
	}
}

func TestConvertValue(t *testing.T) {
	c := Default()
	cases := []struct {
		v        float64
		from, to string
		want     float64
		err      error
	}{
		{0.115, "fraction", "%", 11.5, nil},
		{11.5, "pct", "fraction", 0.115, nil},
		{212, "°F", "°C", 100, nil},
		{20, "degC", "degF", 68, nil},
		{0, "degC", "K", 273.15, nil},
		{350, "g", "kg", 0.35, nil},
		{6.5, "pH", "pH", 6.5, nil},
		{1, "pH", "aw", 0, ErrIncompatibleUnit},
		{1, "kg", "L", 0, ErrIncompatibleUnit},
		{1, "furlong", "m", 0, ErrUnknownUnit},
		{90, "min", "h", 1.5, nil},
	}
	for _, tc := range cases {
		got, err := c.ConvertValue(tc.v, tc.from, tc.to)
		if tc.err != nil {
			if !errors.Is(err, tc.err) {
				t.Fatalf("%v %s→%s: want %v, got %v", tc.v, tc.from, tc.to, tc.err, err)
			}
			continue
		}
		if err != nil || !near(got, tc.want) {
			t.Fatalf("%v %s→%s: got %v %v, want %v", tc.v, tc.from, tc.to, got, err, tc.want)
		}
	}
}

func TestDefaultCatalogueIsConsistent(t *testing.T) {
	c := Default()
	seen := map[string]bool{}
	for _, u := range DefaultUnits {
		k := lower(u.Code)
		if seen[k] {
			t.Fatalf("duplicate code %s", u.Code)
		}
		seen[k] = true
		if !ValidFamily(u.Family) {
			t.Fatalf("%s: bad family %s", u.Code, u.Family)
		}
		switch u.Family {
		case Packaging, Temperature, Other:
			if u.ToRef != 0 {
				t.Fatalf("%s: %s units have no fixed factor", u.Code, u.Family)
			}
		default:
			if u.ToRef <= 0 {
				t.Fatalf("%s: needs a factor", u.Code)
			}
		}
	}
	for a, code := range DefaultAliases {
		if _, ok := c.Lookup(code); !ok {
			t.Fatalf("alias %q points at unknown %q", a, code)
		}
		if seen[lower(a)] {
			t.Fatalf("alias %q shadows a code", a)
		}
	}
	for _, f := range []Family{Mass, Volume, Count, Length, Area, Time, Ratio} {
		ref := 0
		for _, u := range DefaultUnits {
			if u.Family == f && u.ToRef == 1 {
				ref++
			}
		}
		if ref < 1 {
			t.Fatalf("family %s has no reference unit", f)
		}
	}
}

func lower(s string) string {
	b := []byte(s)
	for i, ch := range b {
		if ch >= 'A' && ch <= 'Z' {
			b[i] = ch + 32
		}
	}
	return string(b)
}
