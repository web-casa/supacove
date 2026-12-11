package verifier_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/dumper"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	platformpkg "github.com/web-casa/supacove/backend/internal/platform"
	"github.com/web-casa/supacove/backend/internal/recovery"
	"github.com/web-casa/supacove/backend/internal/verifier"
)

func pickFreePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected *net.TCPAddr")
	}
	port := strconv.Itoa(addr.Port)
	_ = ln.Close()
	return port
}

func startLocalPG(t *testing.T, ctx context.Context, pgBin, user string) (port string, runSQL func(db, sql string) string) {
	t.Helper()
	port = pickFreePort(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "pgdata")
	sockDir, err := os.MkdirTemp("", "sb-v051-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	runCmd := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(pgBin, name), args...)
		cmd.Env = []string{"HOME=" + root, "LC_ALL=C", "LANG=C", "TZ=UTC", "PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
		return string(out)
	}

	runCmd("initdb", "-D", dataDir, "-A", "trust", "-U", user)
	pgOpts := fmt.Sprintf("-p %s -c listen_addresses=127.0.0.1 -c unix_socket_directories='%s' -c fsync=off", port, sockDir)
	runCmd("pg_ctl", "-D", dataDir, "-l", filepath.Join(root, "pg.log"), "-o", pgOpts, "-w", "start")
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer stopCancel()
		cmd := exec.CommandContext(stopCtx, filepath.Join(pgBin, "pg_ctl"), "-D", dataDir, "-m", "immediate", "-w", "stop")
		cmd.Env = []string{"HOME=" + root, "LC_ALL=C", "LANG=C", "PATH=" + os.Getenv("PATH")}
		_ = cmd.Run()
	})

	runSQL = func(db, sqlText string) string {
		t.Helper()
		return runCmd("psql", "-h", "127.0.0.1", "-p", port, "-U", user, "-d", db, "-X", "-At", "-v", "ON_ERROR_STOP=1", "-c", sqlText)
	}
	return port, runSQL
}

// TestLivePGV051AllFourGapsEndToEnd exercises all four v0.5.1 capabilities
// against real local PostgreSQL instances:
//  1. Multi-host HA failover URI + channel_binding + target_session_attrs.
//  2. Schema filtering, excludeTableData (with partitioned-parent, zero-hit,
//     and cross-schema extension dependency fail-closed checks), explicit
//     --blobs, and deep verify data_excluded status (0 false empty_violations).
//  3. Companion pg_dumpall --globals-only encrypted export + restore.sh apply.
//  4. Parallel pg_dump -Fd -j 4 -> .dir.tar.age -> embedded pg_restore -j 4
//     verification and real offline `sh restore.sh` restore.
func TestLivePGV051AllFourGapsEndToEnd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("postgres refuses to run as root")
	}
	pgBin := findLocalPGServerBin()
	if pgBin == "" {
		t.Skip("no local /usr/lib/postgresql/{16..19}/bin server installation available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	closedPort := pickFreePort(t) // guaranteed unused port for HA failover
	srcPort, srcSQL := startLocalPG(t, ctx, pgBin, "srcadmin")

	// Seed rich schema: app + scratch + ext_schema + custom role + partitioned
	// table + large object + 200-row orders & audit_logs tables.
	srcSQL("postgres", `CREATE ROLE sb_v051_app_role NOLOGIN;`)
	srcSQL("postgres", `CREATE DATABASE v051_src;`)
	srcSQL("v051_src", `
		CREATE SCHEMA app;
		CREATE SCHEMA scratch;
		CREATE SCHEMA ext_ns;

		CREATE EXTENSION citext SCHEMA ext_ns;

		CREATE TABLE app.orders (
			id serial PRIMARY KEY,
			code text NOT NULL
		);
		INSERT INTO app.orders (code)
		SELECT 'ORD-' || g FROM generate_series(1, 200) g;

		CREATE TABLE app.audit_logs (
			id serial PRIMARY KEY,
			msg text NOT NULL
		);
		INSERT INTO app.audit_logs (msg)
		SELECT 'LOG-' || g FROM generate_series(1, 200) g;

		CREATE TABLE app.events_part (
			id int NOT NULL,
			created_at date NOT NULL
		) PARTITION BY RANGE (created_at);
		CREATE TABLE app.events_part_2026 PARTITION OF app.events_part
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		INSERT INTO app.events_part VALUES (1, '2026-06-01');

		CREATE TABLE scratch.tmp_notes (
			id serial PRIMARY KEY,
			email ext_ns.citext NOT NULL
		);
		INSERT INTO scratch.tmp_notes (email) VALUES ('a@example.com');

		SELECT lo_from_bytea(0, decode('deadbeef', 'hex'));
		ANALYZE;
	`)

	// --- GAP 1: Multi-host HA failover + channel_binding + target_session_attrs ---
	haURI := fmt.Sprintf(
		"postgresql://srcadmin:secret@127.0.0.1:%s,127.0.0.1:%s/v051_src?sslmode=disable&channel_binding=prefer&target_session_attrs=read-write",
		closedPort, srcPort,
	)
	ci, err := pgclient.ParseURI(haURI)
	if err != nil {
		t.Fatalf("ParseURI HA failed: %v", err)
	}
	testRes, err := pgclient.Test(ctx, ci)
	if err != nil {
		t.Fatalf("pgclient.Test HA failover failed: %v", err)
	}
	if testRes.ServerMajor < 16 {
		t.Fatalf("unexpected server major: %d", testRes.ServerMajor)
	}

	// --- GAP 2: Pre-dump filter fail-closed guards ---
	// 2a) Nonexistent schema -> fail closed.
	if _, err := pgclient.CollectDependenciesWithFilter(ctx, ci, pgclient.FilterOptions{
		IncludeSchemas: []string{"no_such_schema"},
	}); err == nil {
		t.Fatal("expected nonexistent includeSchema to fail closed")
	}
	// 2b) Partitioned parent in excludeTableData -> fail closed (Pi P1-7).
	if _, err := pgclient.CollectDependenciesWithFilter(ctx, ci, pgclient.FilterOptions{
		ExcludeTableData: []string{"app.events_part"},
	}); err == nil || !strings.Contains(err.Error(), "partitioned parent") {
		t.Fatalf("expected partitioned parent excludeTableData rejection, got: %v", err)
	}
	// 2c) Cross-schema extension dependency when ext_ns is omitted -> fail closed (Pi P1-6).
	if _, err := pgclient.CollectDependenciesWithFilter(ctx, ci, pgclient.FilterOptions{
		IncludeSchemas: []string{"scratch"},
	}); err == nil || !strings.Contains(err.Error(), "ext_ns") {
		t.Fatalf("expected cross-schema extension dependency error mentioning ext_ns, got: %v", err)
	}
	// 2d) Valid filtered deps: include app, exclude data of app.audit_logs.
	depsFiltered, err := pgclient.CollectDependenciesWithFilter(ctx, ci, pgclient.FilterOptions{
		IncludeSchemas:   []string{"app"},
		ExcludeTableData: []string{"app.audit_logs"},
	})
	if err != nil {
		t.Fatalf("CollectDependenciesWithFilter valid failed: %v", err)
	}
	if depsFiltered.TableCount != 4 { // orders, audit_logs, events_part, events_part_2026
		t.Fatalf("filtered TableCount = %d, want 4", depsFiltered.TableCount)
	}
	if !depsFiltered.HasLargeObjects {
		t.Fatal("expected HasLargeObjects=true")
	}
	// Codex P1-2: citext lives in excluded schema ext_ns and MUST NOT be listed
	// in filtered backup's Extensions (otherwise restore verification would fail).
	for _, ex := range depsFiltered.Extensions {
		if ex.Name == "citext" {
			t.Fatalf("excluded-schema extension citext leaked into filtered dependencies: %+v", depsFiltered.Extensions)
		}
	}

	// Use classic X25519 key so host `age` CLI (< 1.3.0) can also execute the
	// offline restore.sh verification below (PQ hybrid is already covered by pqc_test.go).
	identity, recipient, err := agekey.GenerateClassic()
	if err != nil {
		t.Fatal(err)
	}
	dataRoot := t.TempDir()
	stagingDir := filepath.Join(dataRoot, "staging")
	dumpWorkDir := filepath.Join(dataRoot, "dumpwork")
	dcfg := &dumper.Config{
		StagingDir:  stagingDir,
		DumpWorkDir: dumpWorkDir,
	}
	ver, err := verifier.New(verifier.Config{PGBin: pgBin, BaseDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// --- GAP 2 E2E: Filtered -Fc dump (via HA failover URI) + Deep Verify data_excluded + --blobs ---
	filteredRes, err := dcfg.Run(ctx, 101, dumper.Target{
		Conn:             ci,
		ServerMajor:      testRes.ServerMajor,
		Recipient:        recipient,
		IncludeSchemas:   []string{"app"},
		ExcludeTableData: []string{"app.audit_logs"},
		DumpJobs:         1,
	})
	if err != nil {
		t.Fatalf("filtered dumper.Run failed: %v", err)
	}
	if filteredRes.ArchiveFormat != "custom" {
		t.Fatalf("expected custom format, got %q", filteredRes.ArchiveFormat)
	}

	var srcBaselines []verifier.SourceTableBaseline
	for _, ts := range depsFiltered.TableStats {
		srcBaselines = append(srcBaselines, verifier.SourceTableBaseline{
			Schema: ts.Schema, Name: ts.Name, RelKind: ts.RelKind,
			IsPartition: ts.IsPartition, EstRows: ts.EstRows, LiveTuples: ts.LiveTuples, SizeBytes: ts.SizeBytes,
		})
	}
	vresFiltered := ver.Verify(ctx, verifier.Input{
		CiphertextPath:     filteredRes.ArtifactPath,
		SHA256Hex:          filteredRes.SHA256,
		Identity:           identity,
		ExpectedTables:     depsFiltered.TableCount,
		Platform:           "generic",
		SourceMajor:        testRes.ServerMajor,
		MinRestoreMajor:    filteredRes.MinRestoreMajor,
		ClientMajor:        filteredRes.ClientMajor,
		HasLargeObjects:    true,
		SourceTables:       srcBaselines,
		ExcludedDataTables: []string{"app.audit_logs"},
		RestoreJobs:        2,
		Timeout:            60 * time.Second,
	})
	if vresFiltered.Status != verifier.StatusVerified {
		t.Fatalf("filtered verify failed: status=%s detail=%s", vresFiltered.Status, vresFiltered.Detail)
	}
	if vresFiltered.Report == nil {
		t.Fatal("expected structured VerifyReport")
	}
	if len(vresFiltered.Report.Rows.EmptyViolations) != 0 {
		t.Fatalf("expected 0 empty violations, got %v", vresFiltered.Report.Rows.EmptyViolations)
	}
	if vresFiltered.Report.Objects.LargeObjectsRestored < 1 {
		t.Fatalf("expected Large Object restored via explicit --blobs, got %d", vresFiltered.Report.Objects.LargeObjectsRestored)
	}
	foundExcluded := false
	foundOrders := false
	for _, tb := range vresFiltered.Report.Tables {
		if tb.Schema == "app" && tb.Name == "audit_logs" {
			foundExcluded = true
			if tb.Status != "data_excluded" || tb.RestoredRows != 0 {
				t.Fatalf("audit_logs check = %+v, want status=data_excluded restoredRows=0", tb)
			}
		}
		if tb.Schema == "app" && tb.Name == "orders" {
			foundOrders = true
			if tb.Status != "passed" || tb.RestoredRows != 200 {
				t.Fatalf("orders check = %+v, want status=passed restoredRows=200", tb)
			}
		}
	}
	if !foundExcluded || !foundOrders {
		t.Fatalf("missing expected tables in report: foundExcluded=%v foundOrders=%v", foundExcluded, foundOrders)
	}

	// --- GAP 3: Companion pg_dumpall --globals-only encrypted export ---
	globRes, err := dcfg.RunGlobals(ctx, 102, dumper.Target{
		Conn:        ci,
		ServerMajor: testRes.ServerMajor,
		Recipient:   recipient,
	}, filteredRes.DumpBinPath)
	if err != nil {
		t.Fatalf("RunGlobals failed: %v", err)
	}
	if globRes.ArtifactPath == "" || globRes.SHA256 == "" || !globRes.IncludesRolePasswords {
		t.Fatalf("unexpected GlobalsResult: %+v", globRes)
	}
	// Decrypt globals and assert custom role is present.
	gf, err := os.Open(globRes.ArtifactPath)
	if err != nil {
		t.Fatal(err)
	}
	var globPlain bytes.Buffer
	if err := agekey.DecryptStream(identity, gf, &globPlain); err != nil {
		_ = gf.Close()
		t.Fatalf("decrypt globals failed: %v", err)
	}
	_ = gf.Close()
	if !strings.Contains(globPlain.String(), "sb_v051_app_role") {
		t.Fatalf("globals SQL missing sb_v051_app_role:\n%s", globPlain.String())
	}

	// --- GAP 4: Parallel pg_dump -Fd -j 4 -> .dir.tar.age -> embedded pg_restore -j 4 ---
	depsFull, err := pgclient.CollectDependencies(ctx, ci)
	if err != nil {
		t.Fatalf("CollectDependencies full failed: %v", err)
	}
	dirRes, err := dcfg.Run(ctx, 102, dumper.Target{
		Conn:          ci,
		ServerMajor:   testRes.ServerMajor,
		Recipient:     recipient,
		DumpJobs:      4,
		SourceDBBytes: depsFull.SourceDBBytes,
	})
	if err != nil {
		t.Fatalf("parallel -Fd dumper.Run failed: %v", err)
	}
	if dirRes.ArchiveFormat != "directory_tar" || dirRes.DumpJobs != 4 || !strings.HasSuffix(dirRes.ArtifactPath, ".dir.tar.age") {
		t.Fatalf("unexpected parallel Result: %+v", dirRes)
	}
	// Verify dumpwork has ZERO residual job-dumpdir-* after completion.
	dwEntries, _ := os.ReadDir(dumpWorkDir)
	for _, e := range dwEntries {
		if strings.HasPrefix(e.Name(), "job-dumpdir-") {
			t.Fatalf("residual plaintext directory left in dumpwork: %s", e.Name())
		}
	}

	var extNames []string
	for _, ex := range depsFull.Extensions {
		extNames = append(extNames, ex.Name)
	}
	vresDir := ver.Verify(ctx, verifier.Input{
		CiphertextPath:     dirRes.ArtifactPath,
		SHA256Hex:          dirRes.SHA256,
		Identity:           identity,
		ExpectedTables:     depsFull.TableCount,
		ExpectedExtensions: extNames,
		Platform:           "generic",
		SourceMajor:        testRes.ServerMajor,
		MinRestoreMajor:    dirRes.MinRestoreMajor,
		ClientMajor:        dirRes.ClientMajor,
		HasLargeObjects:    true,
		ArchiveFormat:      "directory_tar",
		RestoreJobs:        4,
		Timeout:            60 * time.Second,
	})
	if vresDir.Status != verifier.StatusVerified {
		t.Fatalf("directory_tar parallel verify failed: status=%s detail=%s", vresDir.Status, vresDir.Detail)
	}
	if vresDir.Report == nil || vresDir.Report.Objects.LargeObjectsRestored < 1 || vresDir.RowsFound < 402 {
		t.Fatalf("unexpected directory_tar verify report: rows=%d report=%+v", vresDir.RowsFound, vresDir.Report)
	}

	// --- GAP 3 + GAP 4 offline recovery kit real `sh restore.sh` execution ---
	if _, err := exec.LookPath("age"); err == nil {
		tgtPort, tgtSQL := startLocalPG(t, ctx, pgBin, "tgtadmin")
		tgtSQL("postgres", `CREATE DATABASE v051_restored;`)

		idFile := filepath.Join(t.TempDir(), "age.key")
		if err := os.WriteFile(idFile, []byte(identity+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		kitScript := recovery.GenerateRestoreScriptWithTables(recovery.KitInput{
			BackupUUID:               "job-102",
			Platform:                 platformpkg.Generic,
			ArtifactFileName:         filepath.Base(dirRes.ArtifactPath),
			ArchiveFormat:            "directory_tar",
			RestoreJobs:              2,
			GlobalsFileName:          filepath.Base(globRes.ArtifactPath),
			GlobalsSHA256:            globRes.SHA256,
			GlobalsIncludesPasswords: globRes.IncludesRolePasswords,
			SourceHost:               "127.0.0.1",
			SHA256:                   dirRes.SHA256,
			KeyID:                    dirRes.EncryptedTo,
			Recipient:                recipient,
			MinRestoreMajor:          dirRes.MinRestoreMajor,
			MinTargetMajor:           dirRes.MinTargetMajor,
		}, depsFull.TableCount)
		kitFile := filepath.Join(t.TempDir(), "restore.sh")
		if err := os.WriteFile(kitFile, []byte(kitScript), 0o600); err != nil {
			t.Fatal(err)
		}

		// Filter out srcadmin CREATE ROLE line collision only? No — fresh cluster has tgtadmin,
		// so CREATE ROLE srcadmin + CREATE ROLE sb_v051_app_role both succeed cleanly!
		targetURI := fmt.Sprintf("postgresql://tgtadmin@127.0.0.1:%s/v051_restored?sslmode=disable&target_session_attrs=read-write", tgtPort)
		cmd := exec.CommandContext(ctx, "sh", kitFile, targetURI, dirRes.ArtifactPath, globRes.ArtifactPath)
		cmd.Env = append(os.Environ(),
			"PATH="+pgBin+":"+os.Getenv("PATH"),
			"AGE_IDENTITY_FILE="+idFile,
			"SUPACOVE_APPLY_GLOBALS=1",
			"SUPACOVE_RESTORE_JOBS=2",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("offline restore.sh (.dir.tar.age + globals) failed: %v\n%s", err, string(out))
		}
		gotRole := strings.TrimSpace(tgtSQL("v051_restored", `SELECT rolname FROM pg_roles WHERE rolname = 'sb_v051_app_role'`))
		if gotRole != "sb_v051_app_role" {
			t.Fatalf("expected sb_v051_app_role to be restored by SUPACOVE_APPLY_GLOBALS=1, got %q", gotRole)
		}
		gotOrders := strings.TrimSpace(tgtSQL("v051_restored", `SELECT count(*) FROM app.orders`))
		if gotOrders != "200" {
			t.Fatalf("expected 200 restored orders via restore.sh -Fd -j 2, got %q", gotOrders)
		}
	}
}
