package verifier

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/web-casa/supacove/backend/internal/pgclient"
)

func TestResolvePreloadOptionsAllowlistAndPGCronSafety(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	libDir := filepath.Join(root, "lib")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create fake .so files for pg_stat_statements, pg_cron, and an untrusted custom lib.
	for _, name := range []string{"pg_stat_statements.so", "pg_cron.so", "evil_ext.so"} {
		if err := os.WriteFile(filepath.Join(libDir, name), []byte("stub"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// pgaudit is allowlisted but its .so is NOT present -> must be skipped cleanly.
	// evil_ext has a .so present but is NOT allowlisted -> must NEVER be preloaded.
	libs, gucs := resolvePreloadOptions(context.Background(), binDir, nil, []string{
		"pg_cron", "pg_stat_statements", "pgaudit", "evil_ext", "vector",
	})

	wantLibs := []string{"pg_cron", "pg_stat_statements"}
	if !slices.Equal(libs, wantLibs) {
		t.Fatalf("libs = %v, want %v", libs, wantLibs)
	}
	// Pi Review P0-2 invariant: pg_cron MUST disable job launching!
	for _, reqGUC := range []string{
		"cron.database_name=postgres",
		"cron.launch_active_jobs=off",
		"cron.max_running_jobs=0",
		"pg_stat_statements.track=none",
	} {
		if !slices.Contains(gucs, reqGUC) {
			t.Fatalf("missing required safe GUC %q in %v", reqGUC, gucs)
		}
	}
}

func TestEmbeddedAvailableExtensionsControlScan(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	extDir := filepath.Join(root, "share", "extension")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"vector.control", "pg_partman.control", "pg_cron.control", "README.txt"} {
		if err := os.WriteFile(filepath.Join(extDir, f), []byte("default_version = '1.0'\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	avail := EmbeddedAvailableExtensions(binDir)
	if avail == nil {
		t.Fatal("expected non-nil availability map")
	}
	for _, want := range []string{"plpgsql", "vector", "pg_partman", "pg_cron"} {
		if !avail[want] {
			t.Fatalf("expected %q to be available, map=%v", want, avail)
		}
	}
	if avail["postgis"] || avail["README.txt"] {
		t.Fatalf("unexpected extension in map: %v", avail)
	}
}

func TestCheckSameHostConflict(t *testing.T) {
	ctx := context.Background()
	managed := []*pgclient.ConnInfo{
		{Host: "db-prod.internal", Port: "5432"},
		{Host: "10.0.0.50", Port: "5433"},
	}
	fakeResolve := func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "db-prod.internal":
			return []net.IP{net.ParseIP("10.0.0.10")}, nil
		case "alias-to-prod.internal":
			return []net.IP{net.ParseIP("10.0.0.10")}, nil
		case "dedicated-verifier.internal":
			return []net.IP{net.ParseIP("10.0.0.99")}, nil
		default:
			return nil, nil
		}
	}

	// Exact hostname + port match -> blocked.
	if err := CheckSameHostConflict(ctx, &pgclient.ConnInfo{Host: "DB-PROD.INTERNAL", Port: ""}, managed, fakeResolve); err == nil {
		t.Fatal("expected same-host error for case-insensitive hostname + default 5432 port")
	}
	// Alias resolving to same IP + port -> blocked.
	if err := CheckSameHostConflict(ctx, &pgclient.ConnInfo{Host: "alias-to-prod.internal", Port: "5432"}, managed, fakeResolve); err == nil {
		t.Fatal("expected same-host error for DNS alias resolving to managed DB IP")
	}
	// Same IP but different port -> allowed (distinct PG instance).
	if err := CheckSameHostConflict(ctx, &pgclient.ConnInfo{Host: "10.0.0.50", Port: "5432"}, managed, fakeResolve); err != nil {
		t.Fatalf("unexpected conflict on distinct port: %v", err)
	}
	// Dedicated host/IP -> allowed.
	if err := CheckSameHostConflict(ctx, &pgclient.ConnInfo{Host: "dedicated-verifier.internal", Port: "5432"}, managed, fakeResolve); err != nil {
		t.Fatalf("unexpected conflict on dedicated verifier host: %v", err)
	}
	// DNS resolution failure -> fail-closed (Pi Review P1-2).
	failResolve := func(_ context.Context, _ string) ([]net.IP, error) {
		return nil, errors.New("dns temporary failure")
	}
	if err := CheckSameHostConflict(ctx, &pgclient.ConnInfo{Host: "unreachable.internal", Port: "5432"}, managed, failResolve); err == nil {
		t.Fatal("expected fail-closed error when target DNS resolution fails")
	}
}

func TestFilterRestoreTOCStripsEventTriggerAndShell(t *testing.T) {
	raw := `;
; Archive created at 2026-12-11
100; 1259 16384 TABLE public orders postgres
101; 3466 16400 EVENT TRIGGER - evil_ddl_hook postgres
102; 0 0 SHELL - bad_shell postgres
103; 1259 16410 VIEW public active_orders postgres
`
	parsed := ParseTOC(raw)
	if !parsed.Parsed {
		t.Fatal("expected TOC to parse")
	}
	filtered, skippedSupa, skippedUnsafe := FilterRestoreTOC(parsed, raw, false)
	if skippedSupa != 0 || skippedUnsafe != 2 {
		t.Fatalf("skippedSupa=%d skippedUnsafe=%d, want 0, 2", skippedSupa, skippedUnsafe)
	}
	if strings.Contains(filtered, "evil_ddl_hook") || strings.Contains(filtered, "bad_shell") {
		t.Fatalf("unsafe TOC entries leaked into filtered list:\n%s", filtered)
	}
	if !strings.Contains(filtered, "TABLE public orders") || !strings.Contains(filtered, "VIEW public active_orders") {
		t.Fatalf("safe TOC entries were erroneously dropped:\n%s", filtered)
	}

	// Fallback line-level stripper works even when TOC contains an unknown descriptor (Codex P1-1).
	rawExotic := "100; 1259 16384 WEIRD_FUTURE_OBJECT public foo postgres\n101; 3466 16400 EVENT TRIGGER - sneaky_evt postgres\n102; 0 0 SHELL - sneaky_shell postgres\n"
	f2, n2 := StripUnsafeTOCLines(rawExotic)
	if n2 != 2 || strings.Contains(f2, "sneaky_evt") || strings.Contains(f2, "sneaky_shell") || !strings.Contains(f2, "WEIRD_FUTURE_OBJECT") {
		t.Fatalf("StripUnsafeTOCLines failed: n=%d filtered=%q", n2, f2)
	}
}

func TestExternalTempDBRegexAndTimescaleSchemaExclusion(t *testing.T) {
	valid := []string{
		"sb_verify_a1b2c3d4_42_1730000000_00ffaa",
		"sb_verify_00000000_1_1700000000_123456",
	}
	for _, s := range valid {
		if !externalTempDBRe.MatchString(s) {
			t.Fatalf("expected %q to match externalTempDBRe", s)
		}
	}
	invalid := []string{
		"sb_verify_prod",
		"sb_verify_ZZZZZZZZ_1_1700000000_123456",
		"postgres",
		"sb_verify_a1b2c3d4_42_1730000000_123456; DROP DATABASE postgres",
	}
	for _, s := range invalid {
		if externalTempDBRe.MatchString(s) {
			t.Fatalf("expected %q NOT to match externalTempDBRe", s)
		}
	}

	if !pgclient.IsTimescaleInternalSchema("_timescaledb_internal") ||
		!pgclient.IsTimescaleInternalSchema("_timescaledb_catalog") ||
		pgclient.IsTimescaleInternalSchema("public") {
		t.Fatal("unexpected IsTimescaleInternalSchema classification")
	}
}
