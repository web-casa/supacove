-- External verification PostgreSQL targets and per-database verification routing mode.
-- +goose Up
CREATE TABLE verify_targets (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    name               TEXT    NOT NULL,
    conn_encrypted     TEXT    NOT NULL,
    sslmode            TEXT    NOT NULL DEFAULT 'require',
    server_version     TEXT    NOT NULL DEFAULT '',
    server_major       INTEGER NOT NULL DEFAULT 0,
    available_exts     TEXT    NOT NULL DEFAULT '[]',
    is_superuser       INTEGER NOT NULL DEFAULT 0,
    allow_same_host    INTEGER NOT NULL DEFAULT 0,
    data_ack_at        INTEGER NOT NULL DEFAULT 0,
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL,
    deleted_at         INTEGER
);
CREATE UNIQUE INDEX idx_verify_targets_name_live
    ON verify_targets(name) WHERE deleted_at IS NULL;

ALTER TABLE databases ADD COLUMN verify_mode TEXT NOT NULL DEFAULT 'auto'
    CHECK (verify_mode IN ('auto', 'embedded', 'external'));
ALTER TABLE databases ADD COLUMN verify_target_id INTEGER REFERENCES verify_targets(id);
CREATE INDEX idx_databases_verify_target ON databases(verify_target_id);

-- +goose Down
DROP INDEX IF EXISTS idx_databases_verify_target;
ALTER TABLE databases DROP COLUMN verify_target_id;
ALTER TABLE databases DROP COLUMN verify_mode;
DROP INDEX IF EXISTS idx_verify_targets_name_live;
DROP TABLE verify_targets;
