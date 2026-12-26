-- Removing a file from a procurement record without erasing it (2026-12-22).
--
-- Files live in the shared public.attachments table, which procurement does not
-- own and does not alter. What procurement knows about a removed file sits here,
-- keyed by the attachment id. The row in public.attachments and the stored
-- object stay for audit; lists hide the file unless asked to show removed ones.
-- The person and the reason are mandatory. Who uploaded a file is already in
-- public.attachments.uploaded_by (an email), so nothing is added for that.
-- Safe to run twice.
CREATE TABLE IF NOT EXISTS attachment_removals (
    attachment_id    TEXT PRIMARY KEY,
    removed_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    removed_by_email TEXT NOT NULL DEFAULT '',
    remove_reason    TEXT NOT NULL CHECK (length(btrim(remove_reason)) > 0)
);
