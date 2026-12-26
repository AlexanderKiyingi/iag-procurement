-- Approval chains stored as data (platform-go approvalchain/chainstore).
--
-- Every row carries the owning service, so services that share a database and a
-- schema cannot read or overwrite each other's chains.
--
-- A chain has versions. Exactly one version is active; at most one is a draft
-- waiting to be confirmed. Confirming a draft retires the active version. Old
-- versions are kept, because a request pins the version it was submitted on
-- ("requisition@3") and keeps walking it after the chain changes.
--
-- Statements are separated by blank lines for migrators that split on ";\n\n".

CREATE TABLE IF NOT EXISTS approval_chains (
    service                TEXT NOT NULL,
    chain_key              TEXT NOT NULL,
    version                INTEGER NOT NULL CHECK (version > 0),
    status                 TEXT NOT NULL CHECK (status IN ('draft', 'active', 'retired', 'discarded')),
    label                  TEXT NOT NULL DEFAULT '',
    terminal_label         TEXT NOT NULL DEFAULT '',
    allow_auto_approve     BOOLEAN NOT NULL DEFAULT FALSE,
    no_successive_approver BOOLEAN NOT NULL DEFAULT FALSE,
    no_repeat_approver     BOOLEAN NOT NULL DEFAULT FALSE,
    -- Set from the service's code, never through the API: a chain that moves
    -- money needs a second person to confirm any change to it.
    moves_money            BOOLEAN NOT NULL DEFAULT FALSE,
    note                   TEXT NOT NULL DEFAULT '',
    drafted_by             TEXT NOT NULL DEFAULT '',
    drafted_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    confirmed_by           TEXT NOT NULL DEFAULT '',
    confirmed_at           TIMESTAMPTZ,
    PRIMARY KEY (service, chain_key, version)
);

CREATE UNIQUE INDEX IF NOT EXISTS approval_chains_one_active
    ON approval_chains (service, chain_key) WHERE status = 'active';

CREATE UNIQUE INDEX IF NOT EXISTS approval_chains_one_draft
    ON approval_chains (service, chain_key) WHERE status = 'draft';

CREATE TABLE IF NOT EXISTS approval_chain_desks (
    service         TEXT NOT NULL,
    chain_key       TEXT NOT NULL,
    version         INTEGER NOT NULL,
    position        INTEGER NOT NULL,
    desk            TEXT NOT NULL,
    label           TEXT NOT NULL DEFAULT '',
    holder_groups   TEXT[] NOT NULL DEFAULT '{}',
    role_patterns   TEXT[] NOT NULL DEFAULT '{}',
    measure         TEXT NOT NULL DEFAULT '',
    min_value       NUMERIC NOT NULL DEFAULT 0 CHECK (min_value >= 0),
    required_perm   TEXT NOT NULL DEFAULT '',
    action_label    TEXT NOT NULL DEFAULT '',
    status_label    TEXT NOT NULL DEFAULT '',
    scope_by        TEXT NOT NULL DEFAULT '',
    allow_requester BOOLEAN NOT NULL DEFAULT FALSE,
    -- A request may name this desk in its skip list (the PM desk for a request
    -- with no project). Only a desk with no minimum may be skippable.
    skippable       BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (service, chain_key, version, desk),
    UNIQUE (service, chain_key, version, position),
    FOREIGN KEY (service, chain_key, version)
        REFERENCES approval_chains (service, chain_key, version) ON DELETE CASCADE
);

-- Who changed an approval route, when, and who confirmed it.
CREATE TABLE IF NOT EXISTS approval_chain_changes (
    id        BIGSERIAL PRIMARY KEY,
    service   TEXT NOT NULL,
    chain_key TEXT NOT NULL,
    version   INTEGER NOT NULL,
    action    TEXT NOT NULL CHECK (action IN ('seeded', 'drafted', 'confirmed', 'discarded')),
    actor     TEXT NOT NULL DEFAULT '',
    note      TEXT NOT NULL DEFAULT '',
    detail    JSONB NOT NULL DEFAULT '{}'::jsonb,
    at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS approval_chain_changes_chain_idx
    ON approval_chain_changes (service, chain_key, id);
