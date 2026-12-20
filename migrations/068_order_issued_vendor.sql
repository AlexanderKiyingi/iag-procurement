-- 068: which supplier an order was issued to.
--
-- The supplier portal listed every order raised for a supplier, drafts and
-- orders still waiting for approval included. It now shows an order once it is
-- approved. An order sent back for approval after a change stays listed for the
-- supplier that already had it, which the status alone cannot tell.
--
-- Safe to run twice.
ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS issued_vendor_id UUID;

-- Orders already out, and any a supplier has answered.
UPDATE purchase_orders SET issued_vendor_id = vendor_id
WHERE issued_vendor_id IS NULL
  AND (lower(btrim(status)) IN ('approved', 'ordered', 'sent', 'issued', 'partially received', 'received', 'closed')
       OR ack_status <> '');
