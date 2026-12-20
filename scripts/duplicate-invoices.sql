-- Supplier invoices recorded more than once. Read only.
-- "approved_copies" above 1 means procurement approved the same document more
-- than once; finance booked the first only, so check those with finance.
-- Run this, and clear what it finds, before adding a unique index on the number.
SELECT v.name                                                          AS supplier,
       array_agg(i.invoice_no ORDER BY i.invoice_date, i.id)           AS numbers,
       array_agg(i.status ORDER BY i.invoice_date, i.id)               AS statuses,
       array_agg(i.amount || ' ' || i.currency ORDER BY i.invoice_date, i.id) AS amounts,
       count(*)                                                        AS copies,
       count(*) FILTER (WHERE lower(btrim(i.status)) IN
             ('approved', 'paid', 'part paid', 'partially paid'))      AS approved_copies
FROM procurement.invoices i
JOIN procurement.vendors v ON v.id = i.vendor_id
WHERE i.invoice_no IS NOT NULL
  AND lower(btrim(i.status)) NOT IN ('rejected', 'cancelled', 'canceled', 'void')
GROUP BY v.id, v.name,
         COALESCE(NULLIF(regexp_replace(lower(i.invoice_no), '[^[:alnum:]]', '', 'g'), ''), btrim(i.invoice_no))
HAVING count(*) > 1
ORDER BY approved_copies DESC, copies DESC, supplier;
