package repo

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// ErrNoFXRate means a requisition or PO is in a currency other than the
// platform base and no rate to base is on file, so its budget impact cannot be
// computed. Approval refuses rather than guessing 1:1 (a USD amount booked as
// the same number of UGX under-reserves the envelope ~3,700×).
var ErrNoFXRate = fmt.Errorf("%w: no exchange rate to base currency", ErrInvalidArgument)

// BaseCurrency is the platform reporting currency for budget envelopes.
// Empty budgets.currency means this base. Override with PROCUREMENT_BASE_CURRENCY.
func BaseCurrency() string {
	if v := strings.TrimSpace(os.Getenv("PROCUREMENT_BASE_CURRENCY")); v != "" {
		return strings.ToUpper(v)
	}
	if v := strings.TrimSpace(os.Getenv("BASE_CURRENCY")); v != "" {
		return strings.ToUpper(v)
	}
	return "UGX"
}

// currencyOrBase returns the trimmed, upper-cased currency, or the base
// currency when blank. Requisitions and POs no longer default to USD.
func currencyOrBase(currency string) string {
	if c := strings.ToUpper(strings.TrimSpace(currency)); c != "" {
		return c
	}
	return BaseCurrency()
}

// fxNow is the clock rate lookups and default rate dates read. A var so
// tests can stand in the 00:00–03:00 EAT window, when the UTC date is still
// yesterday.
var fxNow = time.Now

// LookupFXRateToBase returns the rate to multiply a transactional amount by to
// get base currency, and whether one is known. Base or blank currency → (1, true).
func (p *Procurement) LookupFXRateToBase(ctx context.Context, currency string) (float64, bool, error) {
	r, ok, err := p.lookupFXRateToBase(ctx, nil, currency)
	return moneyFloat(r), ok, err
}

func (p *Procurement) lookupFXRateToBase(ctx context.Context, tx pgx.Tx, currency string) (decimal.Decimal, bool, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	base := BaseCurrency()
	if currency == "" || currency == base {
		return decimal.NewFromInt(1), true, nil
	}
	q := `
		SELECT rate FROM fx_rates
		WHERE currency = $1 AND base_currency = $2 AND as_of_date <= $3::date
		ORDER BY as_of_date DESC LIMIT 1`
	var rate decimal.Decimal
	var err error
	// The business day (Africa/Kampala), the same calendar the rates are
	// saved under: the UTC date lags it from 00:00 to 03:00 EAT, which hid a
	// rate entered for today until 03:00.
	asOf := businessDay(fxNow())
	if tx != nil {
		err = tx.QueryRow(ctx, q, currency, base, asOf).Scan(&rate)
	} else {
		err = p.pool.QueryRow(ctx, q, currency, base, asOf).Scan(&rate)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return decimal.Zero, false, nil
	}
	if err != nil {
		return decimal.Zero, false, err
	}
	if !rate.IsPositive() {
		return decimal.Zero, false, nil
	}
	return rate, true, nil
}

// stampedBaseAmount converts amount to base for the row in table (requisitions
// or purchase_orders). The first call that reserves budget (stamp=true) looks
// the rate up, refuses when none is on file, and freezes it on the row; every
// later call (releases, liquidation) reuses the frozen rate so a reversal always
// matches the reservation. A release against a row that was never stamped
// (nothing was reserved at a known rate) falls back to the current rate, or 1
// with a log line when none exists, because refusing a release would strand
// the reservation.
func (p *Procurement) stampedBaseAmount(ctx context.Context, tx pgx.Tx, table, id string, amount decimal.Decimal, stamp bool) (decimal.Decimal, error) {
	if table != "requisitions" && table != "purchase_orders" {
		return decimal.Zero, fmt.Errorf("stampedBaseAmount: unsupported table %q", table)
	}
	var currency string
	var rate decimal.Decimal
	var stamped bool
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(currency, ''), COALESCE(fx_rate_to_base, 1), fx_rate_stamped_at IS NOT NULL
		FROM `+table+` WHERE id = $1`, id).Scan(&currency, &rate, &stamped)
	if errors.Is(err, pgx.ErrNoRows) {
		return amount, nil
	}
	if err != nil {
		return decimal.Zero, err
	}
	if stamped && rate.IsPositive() {
		return toBaseAmount(amount, rate), nil
	}
	looked, ok, err := p.lookupFXRateToBase(ctx, tx, currency)
	if err != nil {
		return decimal.Zero, err
	}
	if !ok {
		if stamp {
			return decimal.Zero, fmt.Errorf("%w: %s→%s for %s %s; add one with POST /api/v1/fx-rates",
				ErrNoFXRate, currencyOrBase(currency), BaseCurrency(), strings.TrimSuffix(table, "s"), id)
		}
		log.Printf("procurement: releasing %s %s (%s) with no stamped or current FX rate; using 1", table, id, currency)
		looked = decimal.NewFromInt(1)
	}
	if stamp {
		if _, err := tx.Exec(ctx, `
			UPDATE `+table+` SET fx_rate_to_base = $2, fx_rate_stamped_at = NOW() WHERE id = $1`,
			id, looked); err != nil {
			return decimal.Zero, err
		}
	}
	return toBaseAmount(amount, looked), nil
}

// UpsertFXRate stores a rate for commitment conversion.
func (p *Procurement) UpsertFXRate(ctx context.Context, currency, base string, rate float64, asOf time.Time) error {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	base = strings.ToUpper(strings.TrimSpace(base))
	if base == "" {
		base = BaseCurrency()
	}
	if currency == "" || rate <= 0 {
		return fmt.Errorf("%w: currency and a positive rate are required", ErrInvalidArgument)
	}
	if currency == base {
		return fmt.Errorf("%w: currency equals base currency %s", ErrInvalidArgument, base)
	}
	if asOf.IsZero() {
		asOf = fxNow()
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO fx_rates (currency, base_currency, rate, as_of_date)
		VALUES ($1, $2, $3, $4::date)
		ON CONFLICT (currency, base_currency, as_of_date) DO UPDATE SET rate = EXCLUDED.rate`,
		currency, base, money(rate), businessDay(asOf),
	)
	return err
}

// DeleteFXRate removes one stored rate. Documents already converted keep the
// rate stamped on them (fx_rate_to_base), so only future lookups change.
func (p *Procurement) DeleteFXRate(ctx context.Context, currency, base string, asOf time.Time) error {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	base = strings.ToUpper(strings.TrimSpace(base))
	if base == "" {
		base = BaseCurrency()
	}
	if currency == "" || asOf.IsZero() {
		return fmt.Errorf("%w: currency and asOfDate are required", ErrInvalidArgument)
	}
	tag, err := p.pool.Exec(ctx, `
		DELETE FROM fx_rates WHERE currency = $1 AND base_currency = $2 AND as_of_date = $3::date`,
		currency, base, businessDay(asOf))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// FXRate is one stored conversion rate.
type FXRate struct {
	Currency     string  `json:"currency"`
	BaseCurrency string  `json:"baseCurrency"`
	Rate         float64 `json:"rate"`
	AsOfDate     string  `json:"asOfDate"`
}

// ListFXRates returns stored rates, newest first.
func (p *Procurement) ListFXRates(ctx context.Context, limit int) ([]FXRate, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := p.pool.Query(ctx, `
		SELECT currency, base_currency, rate::float8, to_char(as_of_date, 'YYYY-MM-DD')
		FROM fx_rates ORDER BY as_of_date DESC, currency LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FXRate{}
	for rows.Next() {
		var r FXRate
		if err := rows.Scan(&r.Currency, &r.BaseCurrency, &r.Rate, &r.AsOfDate); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// toBaseAmount converts a transactional amount to base. The product is exact
// (decimal multiplication does not round); envelope columns are unconstrained
// NUMERIC, so the full product is stored.
func toBaseAmount(amount, rate decimal.Decimal) decimal.Decimal {
	if !rate.IsPositive() {
		rate = decimal.NewFromInt(1)
	}
	return amount.Mul(rate)
}
