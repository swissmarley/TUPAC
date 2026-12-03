-- Phase 4: preview URLs (RFC 0001 §8.4).
CREATE TABLE previews (
    id         TEXT PRIMARY KEY,
    sandbox_id TEXT NOT NULL,
    port       INTEGER NOT NULL,
    access     TEXT NOT NULL,
    created_at TEXT NOT NULL,
    doc        TEXT NOT NULL,
    UNIQUE (sandbox_id, port)
);
CREATE INDEX previews_sandbox ON previews(sandbox_id);
