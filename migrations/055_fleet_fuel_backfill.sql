-- Fleet fuel history back-fill (fleet.fuel.request_snapshot).
--
-- Procurement's fleet bridge was off while fleet raised, approved and filled
-- fuel requests, so those requisitions were never imported and the FLEET
-- envelopes never saw the spend. Fleet now republishes each past request as a
-- snapshot and procurement creates the requisition in its final state, dated
-- when it was raised. These two columns mark such rows and say what could not
-- be done for them (no open envelope for the month, over budget, no FX rate),
-- which is the list GET /admin/fleet-fuel/backfill reports.
ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS backfilled_at TIMESTAMPTZ;
ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS backfill_note TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS requisitions_backfilled_idx
    ON requisitions (backfilled_at)
    WHERE backfilled_at IS NOT NULL;
