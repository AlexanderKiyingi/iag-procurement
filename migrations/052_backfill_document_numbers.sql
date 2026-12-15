-- 052: give requisitions, purchase orders and RFQs from before 031 a number.
--
-- 031 added doc_no and left older rows NULL, because 027 had destroyed the
-- numbers they used to carry. The frontends then fell back to a built label
-- ("Requisition · Ops · 14 Dec") for those rows. The owner has since decided
-- (readable-numbers plan, N2) that every record gets a real number, old rows
-- included, in creation order.
--
-- The numbers use the same series the service mints today (newDocNo in
-- internal/repo/procurement.go):
--
--     requisitions     PR-<year>-<8 hex>
--     purchase_orders  PO-<year>-<8 hex>
--     rfqs             RFQ-<8 hex>
--
-- The service writes the year as a literal 2026; here each row gets its own
-- created year (2026 when created_at is NULL).
--
-- The series has no counter: the suffix is random and the partial UNIQUE
-- index from 031 is what keeps numbers apart. So there is no counter to
-- advance. Instead each candidate is checked against every number already in
-- the table, issued by the service or earlier in this loop, and redrawn on a
-- clash. A live create that races this migration and draws the same suffix
-- fails on the UNIQUE index, as it always could.
--
-- Rows are numbered in created_at order, then id, so a re-run numbers nothing
-- twice: only rows still NULL are touched.

DO $backfill$
DECLARE
    r         RECORD;
    candidate TEXT;
BEGIN
    FOR r IN
        SELECT id, COALESCE(to_char(created_at, 'YYYY'), '2026') AS yr
        FROM requisitions
        WHERE doc_no IS NULL OR doc_no = ''
        ORDER BY created_at NULLS LAST, id
    LOOP
        LOOP
            candidate := 'PR-' || r.yr || '-' || substr(md5(gen_random_uuid()::text), 1, 8);
            EXIT WHEN NOT EXISTS (SELECT 1 FROM requisitions WHERE doc_no = candidate);
        END LOOP;
        UPDATE requisitions SET doc_no = candidate WHERE id = r.id;
    END LOOP;

    FOR r IN
        SELECT id, COALESCE(to_char(created_at, 'YYYY'), '2026') AS yr
        FROM purchase_orders
        WHERE doc_no IS NULL OR doc_no = ''
        ORDER BY created_at NULLS LAST, id
    LOOP
        LOOP
            candidate := 'PO-' || r.yr || '-' || substr(md5(gen_random_uuid()::text), 1, 8);
            EXIT WHEN NOT EXISTS (SELECT 1 FROM purchase_orders WHERE doc_no = candidate);
        END LOOP;
        UPDATE purchase_orders SET doc_no = candidate WHERE id = r.id;
    END LOOP;

    FOR r IN
        SELECT id
        FROM rfqs
        WHERE doc_no IS NULL OR doc_no = ''
        ORDER BY created_at NULLS LAST, id
    LOOP
        LOOP
            candidate := 'RFQ-' || substr(md5(gen_random_uuid()::text), 1, 8);
            EXIT WHEN NOT EXISTS (SELECT 1 FROM rfqs WHERE doc_no = candidate);
        END LOOP;
        UPDATE rfqs SET doc_no = candidate WHERE id = r.id;
    END LOOP;
END
$backfill$;
