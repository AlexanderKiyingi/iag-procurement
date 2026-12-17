-- 039: procurement gap remediation, phase 1 (budget integrity).
--   * requisitions.upstream_approval records the approval an imported request
--     already carried upstream (PM, contract-management). Imports now land
--     Pending Approval and run procurement's own approval (decision D3); the
--     upstream approval is context only.
--   * procurement.charge_other_dept lets a holder charge a requisition to
--     another department's budget (decision D2). Granted wherever the top
--     requisition approval tier is held, and to Administrators.
-- Statements are separated by blank lines because the migrator splits on ";\n\n".

ALTER TABLE requisitions ADD COLUMN IF NOT EXISTS upstream_approval JSONB;

INSERT INTO auth_permissions (code, name, description) VALUES
    ('procurement.charge_other_dept', 'Can charge other departments',
     'Charge a requisition to a budget that belongs to another department')
ON CONFLICT (code) DO NOTHING;

INSERT INTO auth_group_permissions (group_id, permission_id)
SELECT DISTINCT gp.group_id, np.id
FROM auth_group_permissions gp
JOIN auth_permissions tp ON tp.id = gp.permission_id AND tp.code = 'procurement.approve_requisition_tier3'
JOIN auth_permissions np ON np.code = 'procurement.charge_other_dept'
ON CONFLICT (group_id, permission_id) DO NOTHING;

INSERT INTO auth_group_permissions (group_id, permission_id)
SELECT g.id, p.id
FROM auth_groups g
JOIN auth_permissions p ON p.code = 'procurement.charge_other_dept'
WHERE g.name = 'Administrators'
ON CONFLICT (group_id, permission_id) DO NOTHING;
