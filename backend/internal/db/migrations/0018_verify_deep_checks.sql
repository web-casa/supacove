-- Deep restore verification: per-database read-only SQL checks, manifest integrity hash,
-- verified row count, and bounded structured verification report JSON.
-- +goose Up
ALTER TABLE databases ADD COLUMN verify_checks_json TEXT    NOT NULL DEFAULT '[]';
ALTER TABLE jobs      ADD COLUMN manifest_sha256    TEXT    NOT NULL DEFAULT '';
ALTER TABLE jobs      ADD COLUMN verify_rows        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs      ADD COLUMN verify_report      TEXT    NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE jobs      DROP COLUMN verify_report;
ALTER TABLE jobs      DROP COLUMN verify_rows;
ALTER TABLE jobs      DROP COLUMN manifest_sha256;
ALTER TABLE databases DROP COLUMN verify_checks_json;
