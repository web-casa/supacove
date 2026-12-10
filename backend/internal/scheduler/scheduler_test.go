package scheduler

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/web-casa/supacove/backend/internal/db"
	"github.com/web-casa/supacove/backend/internal/jobs"
)

func TestRedactNotifyScrubsCredentialsAndUTF8(t *testing.T) {
	in := "连接失败 postgres://admin:CANARY-secret-99@db.example.com:5432/appdb password = 'CANARY-kv-88' " + strings.Repeat("中文", 150)
	got := redactNotify(in)
	if strings.Contains(got, "CANARY-secret-99") || strings.Contains(got, "CANARY-kv-88") {
		t.Fatalf("redactNotify leaked password: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("expected UTF-8 truncation ellipsis, got %q", got)
	}
}

func TestFirstCronInitializesCursorWithoutImmediateTrigger(t *testing.T) {
	dataDir := t.TempDir()
	store, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	runner := jobs.NewRunner(store, key, t.TempDir(), func(context.Context) (string, error) { return "", nil }, log)

	// Seed a database with a cron schedule and last_scheduled_at = 0, plus max_age_hours = 1
	// and NO prior successful backups.
	if _, err := store.DB.Exec(`
		INSERT INTO databases (name, platform, env_tag, conn_encrypted, cron_expr, cron_tz, max_age_hours, last_scheduled_at, created_at, updated_at)
		VALUES ('sched-first', 'generic', '', 'x', '0 3 * * *', 'UTC', 1, 0, 0, 0)`); err != nil {
		t.Fatal(err)
	}

	s := New(store.DB, runner, log, time.Hour)
	s.tick(t.Context())

	// Must NOT have enqueued a job immediately, and must have persisted last_scheduled_at > 0.
	var jobCount int
	if err := store.DB.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 0 {
		t.Fatalf("expected 0 jobs on initial cursor init, got %d", jobCount)
	}
	var lastSched int64
	if err := store.DB.QueryRow(`SELECT last_scheduled_at FROM databases WHERE name='sched-first'`).Scan(&lastSched); err != nil {
		t.Fatal(err)
	}
	if lastSched == 0 {
		t.Fatal("expected last_scheduled_at to be persisted via CAS on first tick")
	}

	// Must NOT have emitted a bogus backup_expired notification for a brand-new DB.
	var outboxCount int
	if err := store.DB.QueryRow(`SELECT COUNT(*) FROM notification_outbox`).Scan(&outboxCount); err != nil {
		t.Fatal(err)
	}
	if outboxCount != 0 {
		t.Fatalf("expected 0 expired alerts for never-backed-up DB, got %d", outboxCount)
	}

	// Second tick right after must still not trigger.
	s.tick(t.Context())
	if err := store.DB.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 0 {
		t.Fatalf("expected 0 jobs on second immediate tick, got %d", jobCount)
	}

	// Move cursor back 2 days so the 03:00 UTC slot is genuinely due -> must enqueue 1 job.
	oldCursor := time.Now().UTC().Add(-48 * time.Hour).Unix()
	if _, err := store.DB.Exec(`UPDATE databases SET last_scheduled_at = ? WHERE name='sched-first'`, oldCursor); err != nil {
		t.Fatal(err)
	}
	s.tick(t.Context())
	if err := store.DB.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 1 {
		t.Fatalf("expected 1 job once cron slot passed, got %d", jobCount)
	}
}

func TestDueNowRespectsTimezoneAndZeroCursor(t *testing.T) {
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	if DueNow("0 3 * * *", "UTC", 0, now) {
		t.Fatal("zero cursor must not report due")
	}
	last := time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC).Unix()
	if !DueNow("0 3 * * *", "UTC", last, now) {
		t.Fatal("expected 03:00 UTC slot to be due")
	}
}

func TestStopBeforeStartIsSafe(t *testing.T) {
	s := New(nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second)
	s.Stop()
	s.Stop()
}
