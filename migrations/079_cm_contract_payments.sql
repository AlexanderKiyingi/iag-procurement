-- 079: where the payments stand on a contract copied from Contract Management.
--
-- Contract Management raises, approves and marks these payments; the copy only
-- shows them. cm_payments is the position as it was sent (figures per currency
-- and each payment), NULL until one arrives. cm_payments_at is when it was read
-- there, so an older one arriving late does not replace a newer one.

ALTER TABLE contracts
    ADD COLUMN IF NOT EXISTS cm_payments jsonb,
    ADD COLUMN IF NOT EXISTS cm_payments_at timestamptz;
