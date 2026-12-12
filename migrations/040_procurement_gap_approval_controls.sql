-- 040: procurement gap remediation, phase 2 (approval controls).
--   * requisition_approval_desks.skippable: a caller may skip only desks the
--     chain marks skippable (the PM desk, for fleet/general requests). The
--     amount-banded gm/ceo desks are never skippable; the service refuses it.
--   * purchase_order_approval_tiers / purchase_order_approvals: tiered PO
--     approval (decision D4), the same 0 / 5M / 20M bands as requisitions, gated
--     by procurement.approve_purchase_order_tier1..3.
--   * The PO tier permissions are granted wherever the matching requisition
--     tier permission is held, and to Administrators.
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE requisition_approval_desks ADD COLUMN IF NOT EXISTS skippable BOOLEAN NOT NULL DEFAULT FALSE;

UPDATE requisition_approval_desks SET skippable = TRUE WHERE desk = 'pm';

UPDATE requisition_approval_desks SET skippable = FALSE WHERE desk IN ('gm', 'ceo');

CREATE TABLE IF NOT EXISTS purchase_order_approval_tiers (
    tier INTEGER PRIMARY KEY,
    label TEXT NOT NULL DEFAULT '',
    min_amount NUMERIC NOT NULL DEFAULT 0,
    max_amount NUMERIC,
    required_perm TEXT NOT NULL
);

INSERT INTO purchase_order_approval_tiers (tier, label, min_amount, max_amount, required_perm)
VALUES
    (1, 'Supervisor', 0,        5000000,  'procurement.approve_purchase_order_tier1'),
    (2, 'Manager',    5000000,  20000000, 'procurement.approve_purchase_order_tier2'),
    (3, 'Director',   20000000, NULL,     'procurement.approve_purchase_order_tier3')
ON CONFLICT (tier) DO NOTHING;

CREATE TABLE IF NOT EXISTS purchase_order_approvals (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    po_id UUID NOT NULL REFERENCES purchase_orders (id) ON DELETE CASCADE,
    tier INTEGER NOT NULL,
    actor TEXT NOT NULL DEFAULT '',
    decision TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    decided_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Signatures are cleared (not deleted) when a changed PO goes back for
    -- approval, so the audit trail keeps them.
    voided_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS purchase_order_approvals_po_idx ON purchase_order_approvals (po_id);

CREATE UNIQUE INDEX IF NOT EXISTS uq_purchase_order_approvals_tier
    ON purchase_order_approvals (po_id, tier) WHERE decision = 'approved' AND voided_at IS NULL;

INSERT INTO auth_permissions (code, name, description) VALUES
    ('procurement.approve_purchase_order_tier1', 'Can approve purchase orders (tier 1)', 'Approve purchase orders at tier 1 (lowest amount band)'),
    ('procurement.approve_purchase_order_tier2', 'Can approve purchase orders (tier 2)', 'Approve purchase orders at tier 2 (mid amount band)'),
    ('procurement.approve_purchase_order_tier3', 'Can approve purchase orders (tier 3)', 'Approve purchase orders at tier 3 (highest amount band)')
ON CONFLICT (code) DO NOTHING;

INSERT INTO auth_group_permissions (group_id, permission_id)
SELECT DISTINCT gp.group_id, np.id
FROM auth_group_permissions gp
JOIN auth_permissions tp ON tp.id = gp.permission_id
JOIN auth_permissions np ON np.code = replace(tp.code, 'approve_requisition_tier', 'approve_purchase_order_tier')
WHERE tp.code IN ('procurement.approve_requisition_tier1', 'procurement.approve_requisition_tier2', 'procurement.approve_requisition_tier3')
ON CONFLICT (group_id, permission_id) DO NOTHING;

INSERT INTO auth_group_permissions (group_id, permission_id)
SELECT g.id, p.id
FROM auth_groups g
JOIN auth_permissions p ON p.code IN ('procurement.approve_purchase_order_tier1', 'procurement.approve_purchase_order_tier2', 'procurement.approve_purchase_order_tier3')
WHERE g.name = 'Administrators'
ON CONFLICT (group_id, permission_id) DO NOTHING;
