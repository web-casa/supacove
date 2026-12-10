// Package jobs — Phase 7 data access: schedule/heartbeat configuration,
// webhook CRUD, and the overview protection-state computation.
package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/web-casa/supacove/backend/internal/crypto"
)

// ScheduleConfig is the per-database automation policy: cron schedule,
// freshness threshold, and dead-man switch configuration.
type ScheduleConfig struct {
	DatabaseID           int64
	CronExpr             string
	CronTZ               string
	MaxAgeHours          int
	Paused               bool
	HeartbeatURL         string
	HeartbeatPeriodHours int
	HeartbeatGraceHours  int
	LastScheduledAt      int64
	LastHeartbeatAt      int64
}

// GetSchedule loads one database's automation policy.
func GetSchedule(ctx context.Context, dbh *sql.DB, dbID int64) (*ScheduleConfig, error) {
	var c ScheduleConfig
	var lastSched, lastHB sql.NullInt64
	err := dbh.QueryRowContext(ctx, `
		SELECT id, COALESCE(NULLIF(cron_expr,''),''), COALESCE(NULLIF(cron_tz,''),'UTC'),
		       max_age_hours, schedule_paused,
		       COALESCE(NULLIF(heartbeat_url,''),''), heartbeat_period_hours, heartbeat_grace_hours,
		       last_scheduled_at, last_heartbeat_at
		FROM databases WHERE id = ? AND deleted_at IS NULL`, dbID).
		Scan(&c.DatabaseID, &c.CronExpr, &c.CronTZ, &c.MaxAgeHours, &c.Paused,
			&c.HeartbeatURL, &c.HeartbeatPeriodHours, &c.HeartbeatGraceHours,
			&lastSched, &lastHB)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDatabaseNotFound
	}
	if err != nil {
		return nil, err
	}
	if lastSched.Valid {
		c.LastScheduledAt = lastSched.Int64
	}
	if lastHB.Valid {
		c.LastHeartbeatAt = lastHB.Int64
	}
	return &c, nil
}

// UpdateSchedule persists the automation policy inside a single transaction.
// When cron_expr is newly enabled or cron_expr/cron_tz changes,
// last_scheduled_at is anchored to the current timestamp so the schedule waits
// for the next planned cron slot instead of firing an immediate backup.
func UpdateSchedule(ctx context.Context, dbh *sql.DB, c *ScheduleConfig) error {
	return UpdateScheduleTx(ctx, dbh, c.DatabaseID, func(cur *ScheduleConfig) error {
		*cur = *c
		return nil
	})
}

// UpdateScheduleTx performs an atomic read-modify-write of a database's
// schedule inside a single transaction, eliminating lost updates on concurrent
// partial PUT requests and anchoring last_scheduled_at on cron/tz changes.
func UpdateScheduleTx(ctx context.Context, dbh *sql.DB, dbID int64, mutate func(*ScheduleConfig) error) error {
	tx, err := dbh.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var cur ScheduleConfig
	var lastSched, lastHB sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		SELECT id, COALESCE(NULLIF(cron_expr,''),''), COALESCE(NULLIF(cron_tz,''),'UTC'),
		       max_age_hours, schedule_paused,
		       COALESCE(NULLIF(heartbeat_url,''),''), heartbeat_period_hours, heartbeat_grace_hours,
		       last_scheduled_at, last_heartbeat_at
		FROM databases WHERE id = ? AND deleted_at IS NULL`, dbID).
		Scan(&cur.DatabaseID, &cur.CronExpr, &cur.CronTZ, &cur.MaxAgeHours, &cur.Paused,
			&cur.HeartbeatURL, &cur.HeartbeatPeriodHours, &cur.HeartbeatGraceHours,
			&lastSched, &lastHB)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDatabaseNotFound
	}
	if err != nil {
		return err
	}
	if lastSched.Valid {
		cur.LastScheduledAt = lastSched.Int64
	}
	if lastHB.Valid {
		cur.LastHeartbeatAt = lastHB.Int64
	}
	oldExpr, oldTZ := cur.CronExpr, cur.CronTZ
	if err := mutate(&cur); err != nil {
		return err
	}
	newLastSched := cur.LastScheduledAt
	switch {
	case cur.CronExpr == "":
		newLastSched = 0
	case oldExpr != cur.CronExpr || oldTZ != cur.CronTZ || newLastSched == 0:
		newLastSched = time.Now().Unix()
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE databases SET
		  cron_expr = ?, cron_tz = ?, max_age_hours = ?, schedule_paused = ?,
		  heartbeat_url = ?, heartbeat_period_hours = ?, heartbeat_grace_hours = ?,
		  last_scheduled_at = ?,
		  updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL`,
		cur.CronExpr, cur.CronTZ, cur.MaxAgeHours, boolToInt(cur.Paused),
		cur.HeartbeatURL, cur.HeartbeatPeriodHours, cur.HeartbeatGraceHours,
		newLastSched, dbID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrDatabaseNotFound
	}
	cur.LastScheduledAt = newLastSched
	return tx.Commit()
}

// --- webhooks ---

// WebhookRecord is a stored webhook target.
type WebhookRecord struct {
	ID        int64
	Name      string
	URL       string
	Events    []string
	CreatedAt int64
}

var ErrWebhookNameExists = errors.New("a webhook with this name already exists")

// ValidEventTypes is the subscription vocabulary.
var ValidEventTypes = map[string]bool{
	"backup_failed":       true,
	"backup_expired":      true,
	"verification_failed": true,
}

// CreateWebhook inserts a webhook target (name unique among live rows).
func CreateWebhook(ctx context.Context, dbh *sql.DB, name, url string, events []string) (*WebhookRecord, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return nil, errors.New("name must be 1-100 characters")
	}
	if len(events) == 0 {
		events = []string{"backup_failed", "backup_expired"}
	}
	seen := make(map[string]bool, len(events))
	dedup := make([]string, 0, len(events))
	for _, e := range events {
		if !ValidEventTypes[e] {
			return nil, errors.New("unknown event type: " + e)
		}
		if !seen[e] {
			seen[e] = true
			dedup = append(dedup, e)
		}
	}
	events = dedup
	// Uniqueness among LIVE rows is enforced ATOMICALLY here (the schema
	// intentionally has no unique index: legacy duplicate names were legal
	// data and a renaming migration could collide — round-2 review P2-04).
	res, err := dbh.ExecContext(ctx, `
		INSERT INTO webhooks (name, url, events, created_at)
		SELECT ?, ?, ?, strftime('%s','now')
		WHERE NOT EXISTS (
			SELECT 1 FROM webhooks WHERE name = ? AND deleted_at IS NULL
		)`, name, url, strings.Join(events, ","), name)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrWebhookNameExists
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &WebhookRecord{ID: id, Name: name, URL: url, Events: events, CreatedAt: time.Now().Unix()}, nil
}

// ListWebhooks returns all live webhook targets.
func ListWebhooks(ctx context.Context, dbh *sql.DB) ([]WebhookRecord, error) {
	rows, err := dbh.QueryContext(ctx, `
		SELECT id, name, url, events, created_at FROM webhooks
		WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebhookRecord
	for rows.Next() {
		var w WebhookRecord
		var events string
		if err := rows.Scan(&w.ID, &w.Name, &w.URL, &events, &w.CreatedAt); err != nil {
			return nil, err
		}
		w.Events = strings.Split(events, ",")
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetWebhookByID returns one live webhook record by id.
func GetWebhookByID(ctx context.Context, dbh *sql.DB, id int64) (*WebhookRecord, error) {
	var w WebhookRecord
	var events string
	err := dbh.QueryRowContext(ctx, `
		SELECT id, name, url, events, created_at FROM webhooks
		WHERE id = ? AND deleted_at IS NULL`, id).
		Scan(&w.ID, &w.Name, &w.URL, &events, &w.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	w.Events = strings.Split(events, ",")
	return &w, nil
}

// EncryptLegacyURLs encrypts any legacy plaintext webhook URLs and per-database
// heartbeat URLs in place (leaving empty strings, "-" disable sentinels, and
// already-encrypted enc:v1: values untouched). Idempotent; safe to run at every
// startup. Note: once encrypted, downgrading to a pre-encryption binary is not
// supported.
func EncryptLegacyURLs(ctx context.Context, dbh *sql.DB, key []byte) (int, error) {
	if len(key) != 32 {
		return 0, errors.New("master key must be 32 bytes")
	}
	tx, err := dbh.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	migrated := 0
	type rowPair struct {
		id  int64
		val string
	}

	var hooks []rowPair
	if err := func() error {
		hrows, err := tx.QueryContext(ctx, `
			SELECT id, url FROM webhooks
			WHERE url != '' AND url NOT LIKE ?`, crypto.SecretPrefix+"%")
		if err != nil {
			return fmt.Errorf("scan legacy webhooks: %w", err)
		}
		defer hrows.Close()
		for hrows.Next() {
			var p rowPair
			if err := hrows.Scan(&p.id, &p.val); err != nil {
				return err
			}
			hooks = append(hooks, p)
		}
		return hrows.Err()
	}(); err != nil {
		return 0, err
	}
	for _, h := range hooks {
		enc, err := crypto.EncryptSecretString(key, h.val)
		if err != nil {
			return 0, fmt.Errorf("encrypt webhook %d: %w", h.id, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE webhooks SET url = ? WHERE id = ?`, enc, h.id); err != nil {
			return 0, fmt.Errorf("update webhook %d: %w", h.id, err)
		}
		migrated++
	}

	var dbs []rowPair
	if err := func() error {
		drows, err := tx.QueryContext(ctx, `
			SELECT id, heartbeat_url FROM databases
			WHERE heartbeat_url != '' AND heartbeat_url <> '-' AND heartbeat_url NOT LIKE ?`,
			crypto.SecretPrefix+"%")
		if err != nil {
			return fmt.Errorf("scan legacy heartbeat urls: %w", err)
		}
		defer drows.Close()
		for drows.Next() {
			var p rowPair
			if err := drows.Scan(&p.id, &p.val); err != nil {
				return err
			}
			dbs = append(dbs, p)
		}
		return drows.Err()
	}(); err != nil {
		return 0, err
	}
	for _, d := range dbs {
		enc, err := crypto.EncryptSecretString(key, d.val)
		if err != nil {
			return 0, fmt.Errorf("encrypt heartbeat url for db %d: %w", d.id, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE databases SET heartbeat_url = ? WHERE id = ?`, enc, d.id); err != nil {
			return 0, fmt.Errorf("update heartbeat url for db %d: %w", d.id, err)
		}
		migrated++
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return migrated, nil
}

// DeleteWebhook soft-deletes a target.
func DeleteWebhook(ctx context.Context, dbh *sql.DB, id int64) error {
	res, err := dbh.ExecContext(ctx,
		`UPDATE webhooks SET deleted_at = strftime('%s','now') WHERE id = ? AND deleted_at IS NULL`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- overview (Phase 7 task 4) ---

// OverviewEntry is one database's protection state for the homepage.
type OverviewEntry struct {
	DatabaseID             int64
	Name                   string
	Platform               string
	State                  string // fresh | expired | never
	LastSuccessAt          int64  // 0 = none (snapshot instant, not finish)
	LastSuccessAgeHours    float64
	LastSuccessVerifyState string
	LastJobStatus          string
	SchedulePaused         bool
	ScheduleExpr           string
	ScheduleDue            bool
	MaxAgeHours            int
}

// Overview computes the per-database protection states. The state derives
// from the last SUCCESS only — a failed retry never makes a database
// "fresh" (dev-plan Phase 7: 失败重试中不显示为受保护); it is visible via
// LastJobStatus instead.
func Overview(ctx context.Context, dbh *sql.DB, now time.Time, dueFn func(expr, tz string, lastScheduled int64, now time.Time) bool) ([]OverviewEntry, error) {
	rows, err := dbh.QueryContext(ctx, `
		SELECT d.id, d.name, d.platform, d.max_age_hours, d.schedule_paused,
		       COALESCE(NULLIF(d.cron_expr,''),''),
		       COALESCE(NULLIF(d.cron_tz,''),'UTC'),
		       COALESCE(d.last_scheduled_at, 0),
		       (SELECT j.started_at FROM jobs j WHERE j.database_id = d.id AND j.status = 'succeeded' ORDER BY j.id DESC LIMIT 1),
		       (SELECT COALESCE(j.verify_status,'') FROM jobs j WHERE j.database_id = d.id AND j.status = 'succeeded' ORDER BY j.id DESC LIMIT 1),
		       (SELECT COALESCE(j.status,'') FROM jobs j WHERE j.database_id = d.id ORDER BY j.id DESC LIMIT 1)
		FROM databases d
		WHERE d.deleted_at IS NULL
		ORDER BY d.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OverviewEntry
	for rows.Next() {
		var e OverviewEntry
		var paused int
		var cronTZ string
		var lastScheduled int64
		var lastSuccess sql.NullInt64
		var verifyState, lastJob sql.NullString
		if err := rows.Scan(&e.DatabaseID, &e.Name, &e.Platform, &e.MaxAgeHours, &paused,
			&e.ScheduleExpr, &cronTZ, &lastScheduled, &lastSuccess, &verifyState, &lastJob); err != nil {
			return nil, err
		}
		e.SchedulePaused = paused != 0
		if verifyState.Valid {
			e.LastSuccessVerifyState = verifyState.String
		}
		if lastJob.Valid {
			e.LastJobStatus = lastJob.String
		}
		if lastSuccess.Valid && lastSuccess.Int64 > 0 {
			e.LastSuccessAt = lastSuccess.Int64
			age := now.Sub(time.Unix(lastSuccess.Int64, 0))
			e.LastSuccessAgeHours = age.Hours()
			if e.MaxAgeHours > 0 && age > time.Duration(e.MaxAgeHours)*time.Hour {
				e.State = "expired"
			} else {
				e.State = "fresh"
			}
		} else {
			e.State = "never"
		}
		if e.ScheduleExpr != "" && !e.SchedulePaused && dueFn != nil {
			e.ScheduleDue = dueFn(e.ScheduleExpr, cronTZ, lastScheduled, now)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
