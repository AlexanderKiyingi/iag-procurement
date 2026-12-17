package repo

import "github.com/shopspring/decimal"

// The budget ledger (envelope balances, reservations and releases, FX
// conversion, PO deltas, GRN spend recognition, period carry/lapse and the
// finance mirror) runs in shopspring/decimal so every comparison is exact:
// three reservations of 0.1 against an envelope of 0.3 fit, and 0.01 over is
// refused, with no float epsilon. NUMERIC columns are scanned straight into
// decimal.Decimal and written back as decimal parameters; pgx v5 handles both
// through the type's sql.Scanner / driver.Valuer.
//
// models.Budget and the other JSON models keep float64 so API shapes do not
// change; values cross that boundary only through money and moneyFloat.

// money converts a float64 from a JSON body or a model into a decimal. It uses
// the shortest decimal that round-trips the float, so 0.1 is exactly 0.1 and a
// value that came out of a NUMERIC column with up to 15 significant digits is
// restored exactly.
func money(f float64) decimal.Decimal { return decimal.NewFromFloat(f) }

// moneyFloat converts a ledger decimal back to float64 for a JSON model.
func moneyFloat(d decimal.Decimal) float64 { return d.InexactFloat64() }

// fmt2 renders an amount with two decimals for messages and audit lines.
func fmt2(d decimal.Decimal) string { return d.StringFixed(2) }
