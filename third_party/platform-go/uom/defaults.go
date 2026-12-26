package uom

// The starter catalogue. Finance seeds finance.units and finance.unit_aliases
// with exactly these rows (migration 140_units.sql), and a service that cannot
// reach finance falls back to Default(). Keep the two in step: TestDefault...
// in finance compares them.

// DefaultUnits is the seeded unit list.
var DefaultUnits = []Unit{
	// Mass, reference kg.
	{Code: "kg", Name: "Kilogram", Symbol: "kg", Family: Mass, ToRef: 1, Decimals: 3, ISOCode: "KGM", UCUMCode: "kg"},
	{Code: "g", Name: "Gram", Symbol: "g", Family: Mass, ToRef: 0.001, Decimals: 2, ISOCode: "GRM", UCUMCode: "g"},
	{Code: "mg", Name: "Milligram", Symbol: "mg", Family: Mass, ToRef: 0.000001, Decimals: 0, ISOCode: "MGM", UCUMCode: "mg"},
	{Code: "t", Name: "Tonne", Symbol: "t", Family: Mass, ToRef: 1000, Decimals: 3, ISOCode: "TNE", UCUMCode: "t"},
	// Volume, reference L.
	{Code: "L", Name: "Litre", Symbol: "L", Family: Volume, ToRef: 1, Decimals: 3, ISOCode: "LTR", UCUMCode: "L"},
	{Code: "mL", Name: "Millilitre", Symbol: "mL", Family: Volume, ToRef: 0.001, Decimals: 0, ISOCode: "MLT", UCUMCode: "mL"},
	{Code: "m3", Name: "Cubic metre", Symbol: "m³", Family: Volume, ToRef: 1000, Decimals: 3, ISOCode: "MTQ", UCUMCode: "m3"},
	{Code: "gal", Name: "US gallon", Symbol: "gal", Family: Volume, ToRef: 3.785411784, Decimals: 3, ISOCode: "GLL", UCUMCode: "[gal_us]"},
	// Count, reference pc.
	{Code: "pc", Name: "Piece", Symbol: "pc", Family: Count, ToRef: 1, Decimals: 0, ISOCode: "H87", UCUMCode: "{piece}"},
	{Code: "pair", Name: "Pair", Symbol: "pair", Family: Count, ToRef: 2, Decimals: 0, ISOCode: "PR", UCUMCode: "{pair}"},
	{Code: "dozen", Name: "Dozen", Symbol: "doz", Family: Count, ToRef: 12, Decimals: 0, ISOCode: "DZN", UCUMCode: "{dozen}"},
	// Packaging: the size is set per item.
	{Code: "bag", Name: "Bag", Symbol: "bag", Family: Packaging, Decimals: 0, ISOCode: "BG", UCUMCode: "{bag}"},
	{Code: "sack", Name: "Sack", Symbol: "sack", Family: Packaging, Decimals: 0, ISOCode: "SA", UCUMCode: "{sack}"},
	{Code: "carton", Name: "Carton", Symbol: "ctn", Family: Packaging, Decimals: 0, ISOCode: "CT", UCUMCode: "{carton}"},
	{Code: "box", Name: "Box", Symbol: "box", Family: Packaging, Decimals: 0, ISOCode: "BX", UCUMCode: "{box}"},
	{Code: "pack", Name: "Pack", Symbol: "pack", Family: Packaging, Decimals: 0, ISOCode: "PK", UCUMCode: "{pack}"},
	{Code: "bale", Name: "Bale", Symbol: "bale", Family: Packaging, Decimals: 0, ISOCode: "BL", UCUMCode: "{bale}"},
	{Code: "drum", Name: "Drum", Symbol: "drum", Family: Packaging, Decimals: 0, ISOCode: "DR", UCUMCode: "{drum}"},
	{Code: "jerrycan", Name: "Jerrycan", Symbol: "jcan", Family: Packaging, Decimals: 0, ISOCode: "JY", UCUMCode: "{jerrycan}"},
	{Code: "pallet", Name: "Pallet", Symbol: "plt", Family: Packaging, Decimals: 0, ISOCode: "PX", UCUMCode: "{pallet}"},
	{Code: "roll", Name: "Roll", Symbol: "roll", Family: Packaging, Decimals: 0, ISOCode: "RO", UCUMCode: "{roll}"},
	{Code: "set", Name: "Set", Symbol: "set", Family: Packaging, Decimals: 0, ISOCode: "SET", UCUMCode: "{set}"},
	{Code: "tin", Name: "Tin", Symbol: "tin", Family: Packaging, Decimals: 0, ISOCode: "TN", UCUMCode: "{tin}"},
	{Code: "bottle", Name: "Bottle", Symbol: "btl", Family: Packaging, Decimals: 0, ISOCode: "BO", UCUMCode: "{bottle}"},
	// Length, reference m.
	{Code: "m", Name: "Metre", Symbol: "m", Family: Length, ToRef: 1, Decimals: 3, ISOCode: "MTR", UCUMCode: "m"},
	{Code: "cm", Name: "Centimetre", Symbol: "cm", Family: Length, ToRef: 0.01, Decimals: 1, ISOCode: "CMT", UCUMCode: "cm"},
	{Code: "mm", Name: "Millimetre", Symbol: "mm", Family: Length, ToRef: 0.001, Decimals: 0, ISOCode: "MMT", UCUMCode: "mm"},
	{Code: "km", Name: "Kilometre", Symbol: "km", Family: Length, ToRef: 1000, Decimals: 3, ISOCode: "KMT", UCUMCode: "km"},
	{Code: "mi", Name: "Mile", Symbol: "mi", Family: Length, ToRef: 1609.344, Decimals: 3, ISOCode: "SMI", UCUMCode: "[mi_i]"},
	// Area, reference m².
	{Code: "m2", Name: "Square metre", Symbol: "m²", Family: Area, ToRef: 1, Decimals: 2, ISOCode: "MTK", UCUMCode: "m2"},
	{Code: "ha", Name: "Hectare", Symbol: "ha", Family: Area, ToRef: 10000, Decimals: 4, ISOCode: "HAR", UCUMCode: "har"},
	// Time, reference s.
	{Code: "s", Name: "Second", Symbol: "s", Family: Time, ToRef: 1, Decimals: 0, ISOCode: "SEC", UCUMCode: "s"},
	{Code: "min", Name: "Minute", Symbol: "min", Family: Time, ToRef: 60, Decimals: 2, ISOCode: "MIN", UCUMCode: "min"},
	{Code: "h", Name: "Hour", Symbol: "h", Family: Time, ToRef: 3600, Decimals: 2, ISOCode: "HUR", UCUMCode: "h"},
	{Code: "d", Name: "Day", Symbol: "d", Family: Time, ToRef: 86400, Decimals: 2, ISOCode: "DAY", UCUMCode: "d"},
	// Temperature: offsets, not factors (see ConvertValue).
	{Code: "degC", Name: "Degree Celsius", Symbol: "°C", Family: Temperature, Decimals: 1, ISOCode: "CEL", UCUMCode: "Cel"},
	{Code: "degF", Name: "Degree Fahrenheit", Symbol: "°F", Family: Temperature, Decimals: 1, ISOCode: "FAH", UCUMCode: "[degF]"},
	{Code: "K", Name: "Kelvin", Symbol: "K", Family: Temperature, Decimals: 1, ISOCode: "KEL", UCUMCode: "K"},
	// Ratio, reference %.
	{Code: "pct", Name: "Percent", Symbol: "%", Family: Ratio, ToRef: 1, Decimals: 2, ISOCode: "P1", UCUMCode: "%"},
	{Code: "fraction", Name: "Fraction", Symbol: "fraction", Family: Ratio, ToRef: 100, Decimals: 4, ISOCode: "", UCUMCode: "1"},
	{Code: "ppm", Name: "Parts per million", Symbol: "ppm", Family: Ratio, ToRef: 0.0001, Decimals: 1, ISOCode: "59", UCUMCode: "[ppm]"},
	{Code: "g_per_100g", Name: "Grams per 100 g", Symbol: "g/100 g", Family: Ratio, ToRef: 1, Decimals: 2, ISOCode: "", UCUMCode: "g/(100.g)"},
	// Other: no conversion; a reading must use the spec's own unit.
	{Code: "pH", Name: "pH", Symbol: "pH", Family: Other, Decimals: 2, UCUMCode: "[pH]"},
	{Code: "aw", Name: "Water activity", Symbol: "aw", Family: Other, Decimals: 3, UCUMCode: "1"},
	{Code: "agtron", Name: "Agtron", Symbol: "Agtron", Family: Other, Decimals: 0, UCUMCode: "{Agtron}"},
	{Code: "score", Name: "Score", Symbol: "score", Family: Other, Decimals: 2, UCUMCode: "{score}"},
	{Code: "defects_per_300g", Name: "Defects per 300 g", Symbol: "count/300 g", Family: Other, Decimals: 0, UCUMCode: "{defects}/(300.g)"},
	{Code: "kg_per_h", Name: "Kilograms per hour", Symbol: "kg/h", Family: Other, Decimals: 2, ISOCode: "E93", UCUMCode: "kg/h"},
	{Code: "km_per_h", Name: "Kilometres per hour", Symbol: "km/h", Family: Other, Decimals: 1, ISOCode: "KMH", UCUMCode: "km/h"},
	{Code: "L_per_100km", Name: "Litres per 100 km", Symbol: "L/100 km", Family: Other, Decimals: 2, UCUMCode: "L/(100.km)"},
	{Code: "km_per_L", Name: "Kilometres per litre", Symbol: "km/L", Family: Other, Decimals: 2, UCUMCode: "km/L"},
	{Code: "bar", Name: "Bar", Symbol: "bar", Family: Other, Decimals: 2, ISOCode: "BAR", UCUMCode: "bar"},
	{Code: "psi", Name: "Pounds per square inch", Symbol: "psi", Family: Other, Decimals: 1, ISOCode: "PS", UCUMCode: "[psi]"},
	// Energy, reference kWh (electric vehicles' "fuel").
	{Code: "kWh", Name: "Kilowatt hour", Symbol: "kWh", Family: Energy, ToRef: 1, Decimals: 2, ISOCode: "KWH", UCUMCode: "kW.h"},
	{Code: "MJ", Name: "Megajoule", Symbol: "MJ", Family: Energy, ToRef: 1 / 3.6, Decimals: 2, ISOCode: "3B", UCUMCode: "MJ"},
	{Code: "rpm", Name: "Revolutions per minute", Symbol: "rpm", Family: Other, Decimals: 0, ISOCode: "RPM", UCUMCode: "{rpm}"},
}

// DefaultAliases maps free text found in the services' data to codes. Keys
// are matched ignoring case, so "KG" and "Kg" need no entry of their own.
var DefaultAliases = map[string]string{
	"kgs": "kg", "kilo": "kg", "kilos": "kg", "kilogram": "kg", "kilograms": "kg", "kilogramme": "kg",
	"gm": "g", "gms": "g", "gram": "g", "grams": "g", "gramme": "g", "grm": "g",
	"milligram": "mg", "milligrams": "mg",
	"ton": "t", "tons": "t", "tonne": "t", "tonnes": "t", "mt": "t", "tne": "t",
	"lt": "L", "ltr": "L", "ltrs": "L", "litre": "L", "litres": "L", "liter": "L", "liters": "L",
	"millilitre": "mL", "milliliter": "mL",
	"m³": "m3", "cbm": "m3", "cubic metre": "m3",
	"gallon": "gal", "gallons": "gal", "gals": "gal",
	"ea": "pc", "each": "pc", "pcs": "pc", "piece": "pc", "pieces": "pc", "unit": "pc", "units": "pc", "nos": "pc", "no.": "pc", "pce": "pc",
	"pairs": "pair", "pr": "pair",
	"doz": "dozen", "dozens": "dozen",
	"bags": "bag", "sacks": "sack", "cartons": "carton", "ctn": "carton", "ctns": "carton",
	"boxes": "box", "packs": "pack", "pkt": "pack", "packet": "pack", "packets": "pack",
	"bales": "bale", "drums": "drum", "jerrycans": "jerrycan", "jerry can": "jerrycan", "jcan": "jerrycan",
	"pallets": "pallet", "plt": "pallet", "rolls": "roll", "sets": "set", "tins": "tin", "bottles": "bottle", "btl": "bottle",
	"metre": "m", "metres": "m", "meter": "m", "meters": "m", "mtr": "m",
	"centimetre": "cm", "millimetre": "mm", "kilometre": "km", "kilometres": "km", "kms": "km",
	"mile": "mi", "miles": "mi",
	"m²": "m2", "sqm": "m2", "hectare": "ha", "hectares": "ha",
	"sec": "s", "secs": "s", "second": "s", "seconds": "s",
	"mins": "min", "minute": "min", "minutes": "min",
	"hr": "h", "hrs": "h", "hour": "h", "hours": "h",
	"day": "d", "days": "d",
	"°c": "degC", "celsius": "degC", "deg c": "degC",
	"°f": "degF", "fahrenheit": "degF",
	"kelvin": "K",
	"%":      "pct", "percent": "pct", "per cent": "pct",
	"g/100 g": "g_per_100g", "g/100g": "g_per_100g",
	"count/300 g": "defects_per_300g", "count/300g": "defects_per_300g", "defects/300g": "defects_per_300g",
	"kg/h": "kg_per_h", "kg/hr": "kg_per_h",
	"km/h": "km_per_h", "kmh": "km_per_h", "kph": "km_per_h",
	"l/100 km": "L_per_100km", "l/100km": "L_per_100km",
	"km/l": "km_per_L",
	"kw·h": "kWh", "kw.h": "kWh",
}

var defaultCatalogue = func() *Catalogue {
	us := make([]Unit, len(DefaultUnits))
	for i, u := range DefaultUnits {
		u.Active = true
		us[i] = u
	}
	return NewCatalogue(us, DefaultAliases)
}()

// Default() (live.go) returns this catalogue until finance's list is applied.
