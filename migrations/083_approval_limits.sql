-- 083: how much each person or role may approve.
--
-- level 'department': who approves a department's own requests before they come
-- to Procurement, and up to what amount. A department with nobody named here
-- (department '' names them for every department without its own list) sends
-- its requests straight to Procurement, as before.
-- level 'procurement': the largest amount a person or role may give the last
-- approval for, on requisitions, orders, invoices and petty cash. Nobody named:
-- the approval bands decide alone, as before.
-- Finance keeps its own list for payments. Amounts are in the base currency;
-- no amount means any amount. Safe to run twice.
CREATE TABLE IF NOT EXISTS approval_limits (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    level TEXT NOT NULL CHECK (level IN ('department', 'procurement')),
    department TEXT NOT NULL DEFAULT '',
    holder_kind TEXT NOT NULL CHECK (holder_kind IN ('person', 'role')),
    -- A person's sign-in email, or a role's name.
    holder TEXT NOT NULL CHECK (btrim(holder) <> ''),
    holder_name TEXT NOT NULL DEFAULT '',
    max_amount NUMERIC CHECK (max_amount > 0),
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (level = 'department' OR department = '')
);
CREATE UNIQUE INDEX IF NOT EXISTS approval_limits_holder_idx
    ON approval_limits (level, lower(department), holder_kind, lower(holder));
