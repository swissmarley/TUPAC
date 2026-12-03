-- Phase 5: cluster membership (RFC 0001 §12).
CREATE TABLE nodes (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    created_at TEXT NOT NULL,
    doc        TEXT NOT NULL
);
CREATE TABLE join_tokens (
    id         TEXT PRIMARY KEY,
    hash       BLOB NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at    TEXT,
    used_by    TEXT
);
-- Where each remote sandbox lives (local sandboxes are in the sandboxes table).
CREATE TABLE sandbox_nodes (
    sandbox_id TEXT PRIMARY KEY,
    node_id    TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX sandbox_nodes_node ON sandbox_nodes(node_id);
