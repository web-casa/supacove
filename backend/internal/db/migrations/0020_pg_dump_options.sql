-- Per-database pg_dump filtering, companion globals export, and parallel dump/restore options.
-- +goose Up
ALTER TABLE databases ADD COLUMN dump_schemas            TEXT    NOT NULL DEFAULT '[]';
ALTER TABLE databases ADD COLUMN dump_exclude_schemas    TEXT    NOT NULL DEFAULT '[]';
ALTER TABLE databases ADD COLUMN dump_exclude_table_data TEXT    NOT NULL DEFAULT '[]';
ALTER TABLE databases ADD COLUMN dump_include_globals    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE databases ADD COLUMN dump_jobs               INTEGER NOT NULL DEFAULT 1 CHECK (dump_jobs BETWEEN 1 AND 8);
ALTER TABLE databases ADD COLUMN restore_jobs            INTEGER NOT NULL DEFAULT 1 CHECK (restore_jobs BETWEEN 1 AND 8);

ALTER TABLE jobs ADD COLUMN archive_format     TEXT    NOT NULL DEFAULT 'custom';
ALTER TABLE jobs ADD COLUMN dump_jobs          INTEGER NOT NULL DEFAULT 1 CHECK (dump_jobs BETWEEN 1 AND 8);
ALTER TABLE jobs ADD COLUMN globals_path       TEXT    NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN globals_sha256     TEXT    NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN globals_size       INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN remote_globals_key TEXT    NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE jobs DROP COLUMN remote_globals_key;
ALTER TABLE jobs DROP COLUMN globals_size;
ALTER TABLE jobs DROP COLUMN globals_sha256;
ALTER TABLE jobs DROP COLUMN globals_path;
ALTER TABLE jobs DROP COLUMN dump_jobs;
ALTER TABLE jobs DROP COLUMN archive_format;

ALTER TABLE databases DROP COLUMN restore_jobs;
ALTER TABLE databases DROP COLUMN dump_jobs;
ALTER TABLE databases DROP COLUMN dump_include_globals;
ALTER TABLE databases DROP COLUMN dump_exclude_table_data;
ALTER TABLE databases DROP COLUMN dump_exclude_schemas;
ALTER TABLE databases DROP COLUMN dump_schemas;
