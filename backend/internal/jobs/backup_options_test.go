package jobs

import (
	"context"
	"testing"

	"github.com/web-casa/supacove/backend/internal/db"
)

func TestBackupOptionsValidation(t *testing.T) {
	valid := BackupOptions{
		IncludeSchemas:   []string{"public", "app_v2", "public"}, // deduped
		ExcludeTableData: []string{"public.audit_logs", "app_v2.events_2025"},
		IncludeGlobals:   true,
		DumpJobs:         4,
		RestoreJobs:      2,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid options, got: %v", err)
	}
	if len(valid.IncludeSchemas) != 2 {
		t.Fatalf("expected deduped includeSchemas=2, got %v", valid.IncludeSchemas)
	}

	badCases := []struct {
		name string
		opts BackupOptions
	}{
		{"uppercase schema", BackupOptions{IncludeSchemas: []string{"Public"}}},
		{"pg_catalog", BackupOptions{IncludeSchemas: []string{"pg_catalog"}}},
		{"information_schema", BackupOptions{ExcludeSchemas: []string{"information_schema"}}},
		{"pg_toast", BackupOptions{ExcludeSchemas: []string{"pg_toast_1234"}}},
		{"timescaledb internal", BackupOptions{ExcludeSchemas: []string{"_timescaledb_internal"}}},
		{"overlap", BackupOptions{IncludeSchemas: []string{"public"}, ExcludeSchemas: []string{"public"}}},
		{"table without schema", BackupOptions{ExcludeTableData: []string{"audit_logs"}}},
		{"uppercase table", BackupOptions{ExcludeTableData: []string{"public.AuditLogs"}}},
		{"wildcard table", BackupOptions{ExcludeTableData: []string{"public.audit_*"}}},
		{"system schema table", BackupOptions{ExcludeTableData: []string{"pg_catalog.pg_class"}}},
		{"dumpJobs too high", BackupOptions{DumpJobs: 9}},
		{"dumpJobs negative", BackupOptions{DumpJobs: -1}},
		{"restoreJobs too high", BackupOptions{RestoreJobs: 16}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.opts
			if err := o.Validate(); err == nil {
				t.Errorf("expected error for %s (%+v)", tc.name, tc.opts)
			}
		})
	}
}

func TestBackupOptionsDBRoundTrip(t *testing.T) {
	store, err := db.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	dbh := store.DB

	res, err := dbh.Exec(`INSERT INTO databases (name, platform, env_tag, conn_encrypted, sslmode, created_at, updated_at)
		VALUES ('app', 'generic', 'prod', 'enc', 'require', 1, 1)`)
	if err != nil {
		t.Fatalf("insert db: %v", err)
	}
	dbID, _ := res.LastInsertId()

	got, err := GetDatabaseBackupOptions(dbh, dbID)
	if err != nil {
		t.Fatalf("get defaults: %v", err)
	}
	if got.DumpJobs != 1 || got.RestoreJobs != 1 || got.IncludeGlobals || len(got.IncludeSchemas) != 0 {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	want := BackupOptions{
		IncludeSchemas:   []string{"public", "billing"},
		ExcludeSchemas:   []string{"staging"},
		ExcludeTableData: []string{"public.sessions"},
		IncludeGlobals:   true,
		DumpJobs:         4,
		RestoreJobs:      3,
	}
	saved, err := SetDatabaseBackupOptions(dbh, dbID, want)
	if err != nil {
		t.Fatalf("set options: %v", err)
	}
	if !saved.IncludeGlobals || saved.DumpJobs != 4 || saved.RestoreJobs != 3 {
		t.Fatalf("unexpected saved: %+v", saved)
	}
	reloaded, err := GetDatabaseBackupOptions(dbh, dbID)
	if err != nil {
		t.Fatalf("reload options: %v", err)
	}
	if len(reloaded.IncludeSchemas) != 2 || len(reloaded.ExcludeSchemas) != 1 ||
		len(reloaded.ExcludeTableData) != 1 || !reloaded.IncludeGlobals ||
		reloaded.DumpJobs != 4 || reloaded.RestoreJobs != 3 {
		t.Fatalf("unexpected reloaded: %+v", reloaded)
	}

	// Corrupt JSON in DB must fail closed instead of silently reverting to full backup (Pi-2 P1-3).
	if _, err := dbh.Exec(`UPDATE databases SET dump_exclude_table_data = '{corrupt' WHERE id = ?`, dbID); err != nil {
		t.Fatal(err)
	}
	if _, err := GetDatabaseBackupOptions(dbh, dbID); err == nil {
		t.Fatal("expected corrupt backup options JSON to fail closed")
	}
}
