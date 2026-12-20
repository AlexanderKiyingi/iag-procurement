-- 062: tenders (plan 3.3).
--
--   * rfq_awards: what an award raised, one row per order: the winning quote,
--     its supplier, the order, and the RFQ lines it was won for. A single-winner
--     award has one row covering every line; a split award has one per supplier.
--   * rfqs.award_kind / quotes_counted / min_quotes: how it was awarded and how
--     many quotes counted against how many the rule asked for.
--   * rfqs.score_weights: optional weighted scoring (price, delivery, quality,
--     technical, in percent), set before the closing date and locked after it.
--   * rfq_scores: the evaluators' scores for the criteria a person judges. The
--     price score is worked out from the prices once the quotes are open.
--   * rfq_due_changes: each change of a closing date, for the notice to the
--     invited suppliers.
--
-- Safe to run twice. Statements are separated by blank lines because the
-- migrator splits on ";\n\n".

ALTER TABLE rfqs
    ADD COLUMN IF NOT EXISTS award_kind TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS quotes_counted INTEGER,
    ADD COLUMN IF NOT EXISTS min_quotes INTEGER,
    ADD COLUMN IF NOT EXISTS score_weights JSONB;

CREATE TABLE IF NOT EXISTS rfq_awards (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    rfq_id UUID NOT NULL REFERENCES rfqs (id) ON DELETE CASCADE,
    quote_id UUID REFERENCES rfq_quotes (id) ON DELETE SET NULL,
    vendor_id UUID NOT NULL REFERENCES vendors (id),
    po_id UUID REFERENCES purchase_orders (id) ON DELETE SET NULL,
    rfq_line_ids UUID[] NOT NULL DEFAULT '{}',
    created_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_rfq_awards_rfq ON rfq_awards (rfq_id);

CREATE INDEX IF NOT EXISTS idx_rfq_awards_po ON rfq_awards (po_id) WHERE po_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS rfq_scores (
    quote_id UUID NOT NULL REFERENCES rfq_quotes (id) ON DELETE CASCADE,
    criterion TEXT NOT NULL CHECK (criterion IN ('delivery', 'quality', 'technical')),
    score NUMERIC NOT NULL CHECK (score >= 0 AND score <= 100),
    scored_by TEXT NOT NULL DEFAULT '',
    scored_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (quote_id, criterion)
);

CREATE TABLE IF NOT EXISTS rfq_due_changes (
    id BIGSERIAL PRIMARY KEY,
    rfq_id UUID NOT NULL REFERENCES rfqs (id) ON DELETE CASCADE,
    old_due DATE,
    new_due DATE,
    invited_count INTEGER NOT NULL DEFAULT 0,
    changed_by TEXT NOT NULL DEFAULT '',
    changed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_rfq_due_changes_rfq ON rfq_due_changes (rfq_id, id);
