-- 064: emails to suppliers (plan 4.3), written in the transaction that causes
-- them and sent after commit, like budget_alert_emails (043).
--
-- A message type is recorded only while its setting message.<type> is on, so
-- switching one on later does not send a backlog. dedupe_key stops the same
-- fact being queued twice (a retried approval, two copies of the timer).
-- next_attempt_at doubles as the claim lease. A tender decision is held until
-- the tender is awarded, so nothing leaves a sealed tender before opening.
--
-- Safe to run twice.
CREATE TABLE IF NOT EXISTS supplier_messages (
    id              BIGSERIAL PRIMARY KEY,
    message_type    TEXT NOT NULL,
    vendor_id       UUID NOT NULL,
    subject_type    TEXT NOT NULL,
    subject_id      TEXT NOT NULL,
    subject_ref     TEXT NOT NULL DEFAULT '',
    title           TEXT NOT NULL,
    body            TEXT NOT NULL,
    dedupe_key      TEXT UNIQUE,
    status          TEXT NOT NULL DEFAULT 'pending',
    attempts        INT NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    recipients      TEXT NOT NULL DEFAULT '',
    last_error      TEXT NOT NULL DEFAULT '',
    created_by      TEXT NOT NULL DEFAULT '',
    resend_of       BIGINT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at         TIMESTAMPTZ,
    CONSTRAINT supplier_messages_status_chk CHECK (status IN ('pending', 'sent', 'skipped', 'failed'))
);

CREATE INDEX IF NOT EXISTS supplier_messages_due_idx
    ON supplier_messages (next_attempt_at, id) WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS supplier_messages_subject_idx
    ON supplier_messages (subject_type, subject_id, id);
