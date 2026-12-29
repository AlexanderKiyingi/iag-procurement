-- 077: remove one leftover test order, PO-2026-0001 ("QAQM7FH RFQ cleaning").
--
-- An automated check created it on 2026-12-26 and cancelled it. It had been
-- approved, so the service refuses to delete it (a real supplier could be
-- holding such an order), and it keeps the test budget QAQM7FH-BUD, its
-- requisition and its RFQ in the live lists. The supplier is a made-up one.
-- Everything else from that check is deleted through the service afterwards.
--
-- The row must match on id, number, title and status, and have nothing
-- received or billed against it. On any other database this does nothing.
-- Order lines and approvals go with the order. The issued copy has no foreign
-- key, so it is removed here.
WITH gone AS (
    DELETE FROM purchase_orders po
    WHERE po.id = 'eec25a8a-d01b-4654-b373-aeda1c6768a0'
      AND po.doc_no = 'PO-2026-0001'
      AND po.title = 'QAQM7FH RFQ cleaning'
      AND lower(btrim(po.status)) = 'cancelled'
      AND NOT po.budget_committed
      AND po.spent_recognized = 0
      AND NOT EXISTS (SELECT 1 FROM grns g WHERE g.po_id::text = po.id::text)
      AND NOT EXISTS (SELECT 1 FROM invoices i WHERE i.po_id::text = po.id::text)
    RETURNING po.id
), copies AS (
    DELETE FROM purchase_order_issues c USING gone WHERE c.po_id = gone.id
)
INSERT INTO audit_entries (username, action, target, detail)
SELECT 'migration 077', 'delete', gone.id::text, 'test purchase order PO-2026-0001 removed' FROM gone;
