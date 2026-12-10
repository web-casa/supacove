-- Hardening migration:
-- 1. Track per-target webhook delivery progress on notification_outbox so
--    retries only re-send to failed targets instead of spamming healthy ones.
-- 2. Add (database_id, id DESC) index on jobs to match latest-job, overview,
--    retention, and metrics queries.
-- +goose Up
ALTER TABLE notification_outbox ADD COLUMN delivered_targets TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_jobs_database_id ON jobs(database_id, id DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_jobs_database_id;
ALTER TABLE notification_outbox DROP COLUMN delivered_targets;
