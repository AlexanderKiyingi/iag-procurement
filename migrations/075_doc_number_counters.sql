-- Document numbers never come back (plan P1, docs/planning/PROCUREMENT_OPEN_ITEMS_PLAN.md).
-- nextSeqNo used to hand out one past the highest number still stored, so
-- deleting the newest request, RFQ, contract or invoice freed its number for
-- the next one. The counter remembers the last number handed out for each
-- series; the next number is one past the larger of it and the highest stored.
-- Gaps after a delete are expected. Rows appear on first use, seeded from the
-- table, so there is no back-fill.
CREATE TABLE IF NOT EXISTS doc_number_counters (
    series     TEXT PRIMARY KEY,
    last_no    INTEGER NOT NULL CHECK (last_no >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
