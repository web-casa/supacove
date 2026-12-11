-- Add SFTP and WebDAV destination columns (non-breaking; S3/R2/B2 rows keep defaults).
-- +goose Up
ALTER TABLE destinations ADD COLUMN auth_mode              TEXT    NOT NULL DEFAULT '';
ALTER TABLE destinations ADD COLUMN host_key               TEXT    NOT NULL DEFAULT '';
ALTER TABLE destinations ADD COLUMN insecure_skip_host_key INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE destinations DROP COLUMN insecure_skip_host_key;
ALTER TABLE destinations DROP COLUMN host_key;
ALTER TABLE destinations DROP COLUMN auth_mode;
