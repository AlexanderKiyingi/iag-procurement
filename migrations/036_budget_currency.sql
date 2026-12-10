-- Multi-currency commitment: envelopes are base-currency; transactional
-- amounts convert via fx_rate_to_base stamped on requisitions / POs.
-- Empty budgets.currency means platform base (PROCUREMENT_BASE_CURRENCY / UGX).

ALTER TABLE budgets ADD COLUMN IF NOT EXISTS currency TEXT NOT NULL DEFAULT '';

ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS fx_rate_to_base NUMERIC(18, 8) NOT NULL DEFAULT 1;

ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS fx_rate_to_base NUMERIC(18, 8) NOT NULL DEFAULT 1;

CREATE TABLE IF NOT EXISTS fx_rates (
    currency      TEXT NOT NULL,
    base_currency TEXT NOT NULL,
    rate          NUMERIC(18, 8) NOT NULL,
    as_of_date    DATE NOT NULL DEFAULT CURRENT_DATE,
    PRIMARY KEY (currency, base_currency, as_of_date)
);

CREATE INDEX IF NOT EXISTS idx_fx_rates_lookup
    ON fx_rates (currency, base_currency, as_of_date DESC);
