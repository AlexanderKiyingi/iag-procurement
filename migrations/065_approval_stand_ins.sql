-- 065: stand-ins and approval reminders (plan 4.4, decision E8).
--
-- A stand-in is a named person who covers an approver for set dates. No
-- permission is lent: the stand-in must hold the approval permission already,
-- which is checked when they sign. The record only lets them sign "X for Y"
-- (and blocks both X and Y from a second signature on that document).
--
-- Reminders are in-app, written once per waiting step by a timer that holds a
-- database lock; the unique key stops a step being reminded twice at one level.
--
-- Safe to run twice.
CREATE TABLE IF NOT EXISTS approval_stand_ins (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stand_in   TEXT NOT NULL,
    for_user   TEXT NOT NULL,
    from_day   DATE NOT NULL,
    to_day     DATE NOT NULL,
    note       TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at TIMESTAMPTZ,
    revoked_by TEXT NOT NULL DEFAULT '',
    CONSTRAINT approval_stand_ins_dates_chk CHECK (to_day >= from_day),
    CONSTRAINT approval_stand_ins_people_chk CHECK (lower(btrim(stand_in)) <> lower(btrim(for_user)))
);

CREATE INDEX IF NOT EXISTS approval_stand_ins_lookup_idx ON approval_stand_ins (lower(stand_in), lower(for_user));

CREATE TABLE IF NOT EXISTS approval_reminders (
    id            BIGSERIAL PRIMARY KEY,
    kind          TEXT NOT NULL,
    doc_id        TEXT NOT NULL,
    doc_ref       TEXT NOT NULL DEFAULT '',
    step_key      TEXT NOT NULL,
    level         TEXT NOT NULL,
    audience_perm TEXT NOT NULL DEFAULT '',
    title         TEXT NOT NULL,
    body          TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    read_at       TIMESTAMPTZ,
    CONSTRAINT approval_reminders_level_chk CHECK (level IN ('reminder', 'escalation')),
    UNIQUE (kind, doc_id, step_key, level)
);
