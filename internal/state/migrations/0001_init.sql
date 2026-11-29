-- TUPAC state schema v1 (RFC 0001 §9.4). Sandboxes and snapshots are stored as JSON
-- documents plus indexed columns so the domain model can evolve without migrations.
CREATE TABLE sandboxes (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL DEFAULT '',
    os            TEXT NOT NULL,
    state         TEXT NOT NULL,
    desired_state TEXT NOT NULL DEFAULT '',
    node_id       TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    doc           TEXT NOT NULL
);
CREATE INDEX sandboxes_state ON sandboxes(state);
CREATE INDEX sandboxes_name ON sandboxes(name);

-- At most one lease per slot index per node, and one lease per sandbox.
CREATE TABLE slot_leases (
    id          TEXT PRIMARY KEY,
    node_id     TEXT NOT NULL,
    slot_index  INTEGER NOT NULL,
    sandbox_id  TEXT NOT NULL UNIQUE,
    epoch       INTEGER NOT NULL,
    acquired_at TEXT NOT NULL,
    UNIQUE (node_id, slot_index)
);

CREATE TABLE kv (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE api_keys (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL DEFAULT '',
    hash         BLOB NOT NULL,
    scopes       TEXT NOT NULL,
    selector     TEXT NOT NULL DEFAULT '',
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    expires_at   TEXT NOT NULL DEFAULT '',
    last_used_at TEXT NOT NULL DEFAULT '',
    revoked_at   TEXT NOT NULL DEFAULT ''
);

CREATE TABLE snapshots (
    id         TEXT PRIMARY KEY,
    sandbox_id TEXT NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    doc        TEXT NOT NULL
);
CREATE INDEX snapshots_sandbox ON snapshots(sandbox_id);

CREATE TABLE events (
    seq     INTEGER PRIMARY KEY AUTOINCREMENT,
    ts      TEXT NOT NULL,
    type    TEXT NOT NULL,
    subject TEXT NOT NULL DEFAULT '',
    actor   TEXT NOT NULL DEFAULT '',
    payload TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX events_ts ON events(ts);

CREATE TABLE idempotency (
    principal    TEXT NOT NULL,
    key          TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    status       INTEGER NOT NULL,
    response     BLOB NOT NULL,
    created_at   TEXT NOT NULL,
    PRIMARY KEY (principal, key)
);
