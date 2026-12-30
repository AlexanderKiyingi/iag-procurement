-- Reverse a service receipt (plan P3, docs/planning/PROCUREMENT_OPEN_ITEMS_PLAN.md).
-- A service cannot be sent back to the supplier, so a posted receipt of
-- services is corrected by reversing it: the order expects the work again, the
-- budget spend comes back off, and finance reverses the GR/IR accrual. The
-- receipt stays, with status Reversed and who, when and why.
ALTER TABLE grns ADD COLUMN IF NOT EXISTS reversed_by TEXT NOT NULL DEFAULT '';
ALTER TABLE grns ADD COLUMN IF NOT EXISTS reversed_at TIMESTAMPTZ;
ALTER TABLE grns ADD COLUMN IF NOT EXISTS reversal_reason TEXT NOT NULL DEFAULT '';
