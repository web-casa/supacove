package verifier_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/web-casa/supacove/backend/internal/pgclient"
	"github.com/web-casa/supacove/backend/internal/verifier"
)

func findLocalPGServerBin() string {
	for _, maj := range []string{"19", "18", "17", "16"} {
		dir := filepath.Join("/usr/lib/postgresql", maj, "bin")
		if _, err := os.Stat(filepath.Join(dir, "postgres")); err == nil {
			if _, err2 := os.Stat(filepath.Join(dir, "pg_dump")); err2 == nil {
				return dir
			}
		}
	}
	return ""
}

// TestLivePGDeepVerifyAndPrivilegeEscalationNeutralized runs against a REAL
// local PostgreSQL server instance (no stubs), exercising:
//  1. pgclient.CollectDependencies (including pg_shdepend schema-only ACL role,
//     partitioned parent + leaf tables, reltuples + n_live_tup).
//  2. Full pg_dump -Fc -> age encrypt -> Verifier.Verify with TOC exact object
//     diff, zero double-counting on partitioned tables, exact row counts, and
//     passing custom read-only SQL checks.
//  3. Pi Review P0-1 exploit proof: a malicious VIEW and SECURITY DEFINER
//     function calling pg_read_file('/etc/passwd') inside the source DB MUST
//     fail with permission denied under sb_verify_owner / sb_verify_reader.
//  4. Decision 4-A silent-empty-table failure detection.
func TestLivePGDeepVerifyAndPrivilegeEscalationNeutralized(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("postgres refuses to run as root")
	}
	pgBin := findLocalPGServerBin()
	if pgBin == "" {
		t.Skip("no local /usr/lib/postgresql/{16..19}/bin server installation available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Pick a free loopback TCP port for the throwaway SOURCE PostgreSQL
	// instance so pgclient (which dials TCP through netguard) connects natively.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected *net.TCPAddr")
	}
	srcPort := strconv.Itoa(tcpAddr.Port)
	_ = ln.Close()

	srcRoot := t.TempDir()
	srcData := filepath.Join(srcRoot, "pgdata")
	srcSock, err := os.MkdirTemp("", "sb-src-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(srcSock) })

	runCmd := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(pgBin, name), args...)
		cmd.Env = []string{"HOME=" + srcRoot, "LC_ALL=C", "LANG=C", "TZ=UTC", "PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
		return string(out)
	}

	runCmd("initdb", "-D", srcData, "-A", "trust", "-U", "srcadmin")
	opts := fmt.Sprintf("-c listen_addresses=127.0.0.1 -c port=%s -c unix_socket_directories='%s' -c fsync=off", srcPort, srcSock)
	runCmd("pg_ctl", "-D", srcData, "-l", filepath.Join(srcData, "pg.log"), "-o", opts, "-w", "start")
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer stopCancel()
		c := exec.CommandContext(stopCtx, filepath.Join(pgBin, "pg_ctl"), "-D", srcData, "-m", "immediate", "-w", "stop")
		_ = c.Run()
	})

	// Seed rich schema: extensions, schema-only ACL grantee, ordinary table,
	// partitioned table + 2 leaf partitions, empty table, view, matview,
	// trigger, function, AND malicious VIEW + SECURITY DEFINER function.
	seedSQL := `
CREATE EXTENSION pg_trgm;
CREATE EXTENSION pgcrypto;
CREATE ROLE schema_only_reader NOLOGIN;
CREATE SCHEMA app;
GRANT USAGE ON SCHEMA app TO schema_only_reader;

CREATE TABLE public.orders (
    id serial PRIMARY KEY,
    total numeric(10,2) NOT NULL,
    note text NOT NULL DEFAULT ''
);
ALTER TABLE public.orders ENABLE ROW LEVEL SECURITY;
CREATE POLICY orders_deny_all ON public.orders FOR SELECT USING (false);
CREATE INDEX idx_orders_note_trgm ON public.orders USING gin (note gin_trgm_ops);
INSERT INTO public.orders (total, note)
SELECT (g * 1.5)::numeric(10,2), 'order-' || g FROM generate_series(1, 500) g;

CREATE TABLE public.events (
    id int NOT NULL,
    yr int NOT NULL,
    payload text NOT NULL
) PARTITION BY LIST (yr);
CREATE TABLE public.events_2025 PARTITION OF public.events FOR VALUES IN (2025);
CREATE TABLE public.events_2026 PARTITION OF public.events FOR VALUES IN (2026);
INSERT INTO public.events (id, yr, payload)
SELECT g, 2025, 'p25-' || g FROM generate_series(1, 150) g;
INSERT INTO public.events (id, yr, payload)
SELECT g, 2026, 'p26-' || g FROM generate_series(1, 200) g;

CREATE TABLE public.empty_audit (
    id serial PRIMARY KEY,
    msg text
);

CREATE VIEW public.active_orders AS
SELECT id, total FROM public.orders WHERE total > 10;

CREATE MATERIALIZED VIEW public.order_totals AS
SELECT count(*) AS cnt, sum(total) AS total_sum FROM public.orders;

CREATE FUNCTION public.touch_orders() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RETURN NEW;
END $$;

CREATE TRIGGER trg_orders_touch
BEFORE INSERT ON public.orders
FOR EACH ROW EXECUTE FUNCTION public.touch_orders();

-- Pi Review P0-1 exploit fixtures: if restored ownership stays on superuser
-- verifier, querying these via sb_verify_reader would escalate to superuser!
CREATE VIEW public.evil_read AS
SELECT pg_read_file('/etc/passwd', 0, 64) AS secret;

CREATE FUNCTION public.evil_fn() RETURNS text
LANGUAGE sql SECURITY DEFINER AS $$
    SELECT pg_read_file('/etc/passwd', 0, 64);
$$;

ANALYZE;
`
	runCmd("psql", "-h", "127.0.0.1", "-p", srcPort, "-U", "srcadmin", "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1", "-c", seedSQL)

	// 1) CollectDependencies via real pgclient over loopback TCP.
	ci := &pgclient.ConnInfo{
		Host:    "127.0.0.1",
		Port:    srcPort,
		User:    "srcadmin",
		DBName:  "postgres",
		SSLMode: "disable",
	}
	deps, err := pgclient.CollectDependencies(ctx, ci)
	if err != nil {
		t.Fatalf("CollectDependencies: %v", err)
	}
	foundSchemaRole := false
	for _, r := range deps.Roles {
		if r == "schema_only_reader" {
			foundSchemaRole = true
		}
	}
	if !foundSchemaRole {
		t.Fatalf("Pi P1-2 regression: schema_only_reader missing from CollectDependencies roles: %v", deps.Roles)
	}
	if len(deps.TableStats) < 4 {
		t.Fatalf("expected >= 4 TableStats entries, got %+v", deps.TableStats)
	}

	// 2) Create real pg_dump -Fc archive and encrypt with age.
	dumpCmd := exec.CommandContext(ctx, filepath.Join(pgBin, "pg_dump"),
		"-h", "127.0.0.1", "-p", srcPort, "-U", "srcadmin", "-d", "postgres", "--format=custom")
	var dumpBuf bytes.Buffer
	dumpCmd.Stdout = &dumpBuf
	var dumpErr bytes.Buffer
	dumpCmd.Stderr = &dumpErr
	if err := dumpCmd.Run(); err != nil {
		t.Fatalf("pg_dump failed: %v\n%s", err, dumpErr.String())
	}

	ageID, ageRcp, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	artPath := filepath.Join(t.TempDir(), "live.dump.age")
	f, err := os.Create(artPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := agekey.EncryptStream(ageRcp, bytes.NewReader(dumpBuf.Bytes()), f); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	artBytes, _ := os.ReadFile(artPath)
	sum := sha256.Sum256(artBytes)
	artSHA := hex.EncodeToString(sum[:])

	var exts []string
	for _, e := range deps.Extensions {
		exts = append(exts, e.Name)
	}
	var srcTables []verifier.SourceTableBaseline
	for _, ts := range deps.TableStats {
		srcTables = append(srcTables, verifier.SourceTableBaseline{
			Schema:      ts.Schema,
			Name:        ts.Name,
			RelKind:     ts.RelKind,
			IsPartition: ts.IsPartition,
			EstRows:     ts.EstRows,
			LiveTuples:  ts.LiveTuples,
			SizeBytes:   ts.SizeBytes,
		})
	}

	v, err := verifier.New(verifier.Config{PGBin: pgBin, BaseDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Case A: Full deep verification with valid custom SQL checks.
	res := v.Verify(ctx, verifier.Input{
		CiphertextPath:      artPath,
		SHA256Hex:           artSHA,
		Identity:            ageID,
		ExpectedTables:      deps.TableCount,
		ExpectedExtensions:  exts,
		Roles:               deps.Roles,
		SourcePhysicalBytes: deps.SourceDBBytes,
		SourceTables:        srcTables,
		SQLChecks: []verifier.SQLCheck{
			{Name: "orders non-empty", Expect: "truthy", SQL: "SELECT count(*) = 500 FROM public.orders -- trailing comment"},
			{Name: "events partitioned sum", Expect: "truthy", SQL: "SELECT count(*) = 350 FROM public.events"},
			{Name: "no negative totals", Expect: "zero_rows", SQL: "SELECT id FROM public.orders WHERE total < 0"},
			{Name: "active view readable", Expect: "non_empty", SQL: "SELECT id FROM public.active_orders LIMIT 1"},
		},
		Timeout: 60 * time.Second,
	})
	if res.Status != verifier.StatusVerified {
		t.Fatalf("Case A failed: status=%q detail=%s report=%+v", res.Status, res.Detail, res.Report)
	}
	if res.Report == nil || !res.Report.TOCParsed {
		t.Fatalf("Case A expected parsed VerifyReport, got %+v", res.Report)
	}
	// Total rows across physical tables: orders(500) + events_2025(150) + events_2026(200) + empty_audit(0) = 850 (NO double count on partitioned parent!)
	if res.RowsFound != 850 || res.Report.Rows.TotalRestored != 850 {
		t.Fatalf("RowsFound = %d, want exactly 850 (no partitioned double-count); tables=%+v", res.RowsFound, res.Report.Tables)
	}
	if res.Report.Objects.PartitionedTables != 1 {
		t.Fatalf("PartitionedTables = %d, want 1", res.Report.Objects.PartitionedTables)
	}
	if res.Report.Objects.ViewsRestored != 2 || res.Report.Objects.MatViewsRestored != 1 || res.Report.Objects.TriggersRestored != 1 {
		t.Fatalf("unexpected object counts: %+v", res.Report.Objects)
	}
	if len(res.Report.SQLChecks) != 4 {
		t.Fatalf("SQLChecks count = %d, want 4", len(res.Report.SQLChecks))
	}

	// Case B: Pi Review P0-1 exploit proof — querying evil_read VIEW and evil_fn()
	// SECURITY DEFINER function MUST FAIL with permission denied (never read /etc/passwd)!
	resExploit := v.Verify(ctx, verifier.Input{
		CiphertextPath:      artPath,
		SHA256Hex:           artSHA,
		Identity:            ageID,
		ExpectedTables:      deps.TableCount,
		ExpectedExtensions:  exts,
		Roles:               deps.Roles,
		SourcePhysicalBytes: deps.SourceDBBytes,
		SourceTables:        srcTables,
		SQLChecks: []verifier.SQLCheck{
			{Name: "evil view escalation", Expect: "non_empty", SQL: "SELECT * FROM public.evil_read"},
			{Name: "evil secdef escalation", Expect: "non_empty", SQL: "SELECT public.evil_fn()"},
		},
		Timeout: 60 * time.Second,
	})
	if resExploit.Status != verifier.StatusFailed || resExploit.Report == nil || len(resExploit.Report.SQLChecks) != 2 {
		t.Fatalf("Case B expected StatusFailed with 2 denied checks, got status=%q detail=%s", resExploit.Status, resExploit.Detail)
	}
	for _, sc := range resExploit.Report.SQLChecks {
		if sc.Passed {
			t.Fatalf("SECURITY FAILURE (Pi P0-1): %s PASSED instead of being denied!", sc.Name)
		}
		if !strings.Contains(sc.Error, "permission denied") {
			t.Fatalf("Case B %s expected permission denied error, got: %q", sc.Name, sc.Error)
		}
		if strings.Contains(sc.Error, "root:") {
			t.Fatalf("SECURITY FAILURE (Pi P0-1): /etc/passwd leaked in %s!", sc.Name)
		}
	}

	// Case C: Decision 4-A silent empty table violation -> StatusFailed.
	tamperedTables := append([]verifier.SourceTableBaseline(nil), srcTables...)
	for i := range tamperedTables {
		if tamperedTables[i].Name == "empty_audit" {
			tamperedTables[i].EstRows = 500
			tamperedTables[i].LiveTuples = 500
		}
	}
	resEmpty := v.Verify(ctx, verifier.Input{
		CiphertextPath:      artPath,
		SHA256Hex:           artSHA,
		Identity:            ageID,
		ExpectedTables:      deps.TableCount,
		ExpectedExtensions:  exts,
		Roles:               deps.Roles,
		SourcePhysicalBytes: deps.SourceDBBytes,
		SourceTables:        tamperedTables,
		Timeout:             60 * time.Second,
	})
	if resEmpty.Status != verifier.StatusFailed || resEmpty.Report == nil || len(resEmpty.Report.Rows.EmptyViolations) != 1 {
		t.Fatalf("Case C expected StatusFailed with 1 empty_violation, got status=%q detail=%s", resEmpty.Status, resEmpty.Detail)
	}
}

func startLocalPGInstance(t *testing.T, ctx context.Context, pgBin, superUser string) (port string, runCmd func(name string, args ...string) string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected *net.TCPAddr")
	}
	port = strconv.Itoa(tcpAddr.Port)
	_ = ln.Close()

	root := t.TempDir()
	dataDir := filepath.Join(root, "pgdata")
	sockDir, err := os.MkdirTemp("", "sb-pg-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	runCmd = func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(pgBin, name), args...)
		cmd.Env = []string{"HOME=" + root, "LC_ALL=C", "LANG=C", "TZ=UTC", "PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
		return string(out)
	}

	runCmd("initdb", "-D", dataDir, "-A", "trust", "-U", superUser)
	opts := fmt.Sprintf("-c listen_addresses=127.0.0.1 -c port=%s -c unix_socket_directories='%s' -c fsync=off", port, sockDir)
	runCmd("pg_ctl", "-D", dataDir, "-l", filepath.Join(dataDir, "pg.log"), "-o", opts, "-w", "start")
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer stopCancel()
		c := exec.CommandContext(stopCtx, filepath.Join(pgBin, "pg_ctl"), "-D", dataDir, "-m", "immediate", "-w", "stop")
		_ = c.Run()
	})
	return port, runCmd
}

// TestLivePGExternalVerifierDualInstance exercises two REAL local PostgreSQL
// instances (Source PG + Dedicated External Verifier PG), proving:
//  1. ProbeExternalTarget detects server major, CREATEDB, superuser, & extensions.
//  2. External SUPERUSER deep verify restores into an ephemeral temp DB, passes
//     all object/row/SQL checks, sets VerifierMode="external" + ChecksSkipped=["acl"],
//     neutralizes P0-1 privilege escalation via ephemeral NOLOGIN roles (NOT
//     pg_read_all_data), and leaves ZERO residual temp DBs and ZERO ephemeral roles.
//  3. External NOSUPERUSER CREATEDB role passes normal backups AND returns honest
//     StatusUnsupported when an archive requires an untrusted extension.
//  4. SweepExternalResiduals drops ONLY aged temp DBs belonging to this instance.
func TestLivePGExternalVerifierDualInstance(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("postgres refuses to run as root")
	}
	pgBin := findLocalPGServerBin()
	if pgBin == "" {
		t.Skip("no local /usr/lib/postgresql/{16..19}/bin server installation available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	srcPort, runSrc := startLocalPGInstance(t, ctx, pgBin, "srcadmin")
	extPort, runExt := startLocalPGInstance(t, ctx, pgBin, "extsuper")

	// Provision a non-superuser CREATEDB role on the external target as well.
	runExt("psql", "-h", "127.0.0.1", "-p", extPort, "-U", "extsuper", "-d", "postgres",
		"-X", "-v", "ON_ERROR_STOP=1", "-c",
		`CREATE ROLE extlimited LOGIN NOSUPERUSER CREATEDB PASSWORD 'extpass';`)

	// Seed source DB with tables, RLS, view, AND malicious SECURITY DEFINER exploit.
	seedSQL := `
CREATE TABLE public.accounts (
    id serial PRIMARY KEY,
    balance numeric(12,2) NOT NULL
);
ALTER TABLE public.accounts ENABLE ROW LEVEL SECURITY;
CREATE POLICY accounts_deny ON public.accounts FOR SELECT USING (false);
INSERT INTO public.accounts (balance)
SELECT (g * 10)::numeric(12,2) FROM generate_series(1, 250) g;

CREATE VIEW public.rich_accounts AS SELECT id, balance FROM public.accounts WHERE balance >= 1000;

-- Classic table inheritance (Codex P2-3): ONLY parent has 10 rows, child has 25 rows -> total 35 (never 60).
CREATE TABLE public.inh_parent (id serial PRIMARY KEY, label text);
CREATE TABLE public.inh_child (extra text) INHERITS (public.inh_parent);
INSERT INTO public.inh_parent (label) SELECT 'p-' || g FROM generate_series(1, 10) g;
INSERT INTO public.inh_child (label, extra) SELECT 'c-' || g, 'x' FROM generate_series(1, 25) g;

CREATE FUNCTION public.ext_evil_fn() RETURNS text
LANGUAGE sql SECURITY DEFINER AS $$
    SELECT pg_read_file('/etc/passwd', 0, 64);
$$;
ANALYZE;
`
	runSrc("psql", "-h", "127.0.0.1", "-p", srcPort, "-U", "srcadmin", "-d", "postgres",
		"-X", "-v", "ON_ERROR_STOP=1", "-c", seedSQL)

	srcCI := &pgclient.ConnInfo{Host: "127.0.0.1", Port: srcPort, User: "srcadmin", DBName: "postgres", SSLMode: "disable"}
	deps, err := pgclient.CollectDependencies(ctx, srcCI)
	if err != nil {
		t.Fatalf("CollectDependencies: %v", err)
	}

	dumpCmd := exec.CommandContext(ctx, filepath.Join(pgBin, "pg_dump"),
		"-h", "127.0.0.1", "-p", srcPort, "-U", "srcadmin", "-d", "postgres", "--format=custom")
	var dumpBuf, dumpErr bytes.Buffer
	dumpCmd.Stdout = &dumpBuf
	dumpCmd.Stderr = &dumpErr
	if err := dumpCmd.Run(); err != nil {
		t.Fatalf("pg_dump failed: %v\n%s", err, dumpErr.String())
	}

	ageID, ageRcp, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	artPath := filepath.Join(t.TempDir(), "ext-live.dump.age")
	f, err := os.Create(artPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := agekey.EncryptStream(ageRcp, bytes.NewReader(dumpBuf.Bytes()), f); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	artBytes, _ := os.ReadFile(artPath)
	sum := sha256.Sum256(artBytes)
	artSHA := hex.EncodeToString(sum[:])

	var srcTables []verifier.SourceTableBaseline
	for _, ts := range deps.TableStats {
		srcTables = append(srcTables, verifier.SourceTableBaseline{
			Schema: ts.Schema, Name: ts.Name, RelKind: ts.RelKind,
			IsPartition: ts.IsPartition, EstRows: ts.EstRows, LiveTuples: ts.LiveTuples, SizeBytes: ts.SizeBytes,
		})
	}

	extSuperCI := &pgclient.ConnInfo{Host: "127.0.0.1", Port: extPort, User: "extsuper", DBName: "postgres", SSLMode: "disable"}
	extLimitedCI := &pgclient.ConnInfo{Host: "127.0.0.1", Port: extPort, User: "extlimited", Password: "extpass", DBName: "postgres", SSLMode: "disable"}

	// 1) Live ProbeExternalTarget checks.
	probeSuper, err := verifier.ProbeExternalTarget(ctx, extSuperCI)
	if err != nil {
		t.Fatalf("ProbeExternalTarget(super): %v", err)
	}
	if !probeSuper.IsSuperuser || !probeSuper.CanCreateDB || probeSuper.ServerMajor < 16 {
		t.Fatalf("unexpected super probe: %+v", probeSuper)
	}
	probeLim, err := verifier.ProbeExternalTarget(ctx, extLimitedCI)
	if err != nil {
		t.Fatalf("ProbeExternalTarget(limited): %v", err)
	}
	if probeLim.IsSuperuser || !probeLim.CanCreateDB {
		t.Fatalf("unexpected limited probe: %+v", probeLim)
	}

	v, err := verifier.New(verifier.Config{PGBin: pgBin, BaseDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const instID = "a1b2c3d4"

	// 2) External SUPERUSER verification passes deep checks & leaves 0 residue.
	resSuper := v.Verify(ctx, verifier.Input{
		CiphertextPath: artPath,
		SHA256Hex:      artSHA,
		Identity:       ageID,
		JobID:          101,
		VerifyMode:     "external",
		ExpectedTables: deps.TableCount,
		SourceTables:   srcTables,
		ManagedConns:   []*pgclient.ConnInfo{srcCI},
		ExternalTarget: &verifier.ExternalTarget{
			Name:              "live-ext-super",
			Conn:              extSuperCI,
			InstanceID:        instID,
			ClientBinOverride: pgBin,
		},
		SQLChecks: []verifier.SQLCheck{
			{Name: "accounts exact count", Expect: "truthy", SQL: "SELECT count(*) = 250 FROM public.accounts"},
			{Name: "no negative balances", Expect: "zero_rows", SQL: "SELECT id FROM public.accounts WHERE balance < 0"},
		},
		Timeout: 60 * time.Second,
	})
	if resSuper.Status != verifier.StatusVerified {
		t.Fatalf("external superuser verify failed: status=%q detail=%s", resSuper.Status, resSuper.Detail)
	}
	if resSuper.Report == nil || resSuper.Report.VerifierMode != "external" || resSuper.RowsFound != 285 {
		t.Fatalf("unexpected external superuser report: rows=%d want 285 (250+10+25, no INHERITS double count) rep=%+v", resSuper.RowsFound, resSuper.Report)
	}
	if len(resSuper.Report.ChecksSkipped) != 1 || resSuper.Report.ChecksSkipped[0] != "acl" {
		t.Fatalf("expected checksSkipped=[acl], got %v", resSuper.Report.ChecksSkipped)
	}
	if !strings.HasPrefix(resSuper.Profile, fmt.Sprintf("external:%d (live-ext-super)", probeSuper.ServerMajor)) {
		t.Fatalf("unexpected external profile: %q", resSuper.Profile)
	}

	// Verify ZERO residual temp DBs and ZERO ephemeral sbv_* roles remain!
	remDBs := strings.TrimSpace(runExt("psql", "-h", "127.0.0.1", "-p", extPort, "-U", "extsuper", "-d", "postgres",
		"-X", "-At", "-c", `SELECT count(*) FROM pg_database WHERE datname LIKE 'sb_verify_%'`))
	remRoles := strings.TrimSpace(runExt("psql", "-h", "127.0.0.1", "-p", extPort, "-U", "extsuper", "-d", "postgres",
		"-X", "-At", "-c", `SELECT count(*) FROM pg_roles WHERE rolname LIKE 'sbv_%'`))
	if remDBs != "0" || remRoles != "0" {
		t.Fatalf("external cleanup leaked residue: tempDBs=%s ephemeralRoles=%s", remDBs, remRoles)
	}

	// 3) Pi P0-1 privilege escalation exploit MUST be denied on external superuser target too!
	resExploit := v.Verify(ctx, verifier.Input{
		CiphertextPath: artPath,
		SHA256Hex:      artSHA,
		Identity:       ageID,
		JobID:          102,
		VerifyMode:     "external",
		ExpectedTables: deps.TableCount,
		SourceTables:   srcTables,
		ManagedConns:   []*pgclient.ConnInfo{srcCI},
		ExternalTarget: &verifier.ExternalTarget{
			Name:              "live-ext-super",
			Conn:              extSuperCI,
			InstanceID:        instID,
			ClientBinOverride: pgBin,
		},
		SQLChecks: []verifier.SQLCheck{
			{Name: "external secdef exploit", Expect: "non_empty", SQL: "SELECT public.ext_evil_fn()"},
		},
		Timeout: 60 * time.Second,
	})
	if resExploit.Status != verifier.StatusFailed || resExploit.Report == nil || len(resExploit.Report.SQLChecks) != 1 || resExploit.Report.SQLChecks[0].Passed {
		t.Fatalf("SECURITY FAILURE: external superuser exploit check did not fail: status=%q rep=%+v", resExploit.Status, resExploit.Report)
	}
	if !strings.Contains(resExploit.Report.SQLChecks[0].Error, "permission denied") {
		t.Fatalf("expected permission denied for external exploit, got: %q", resExploit.Report.SQLChecks[0].Error)
	}

	// Confirm zero residual DBs & roles even on failure path!
	remDBs = strings.TrimSpace(runExt("psql", "-h", "127.0.0.1", "-p", extPort, "-U", "extsuper", "-d", "postgres",
		"-X", "-At", "-c", `SELECT count(*) FROM pg_database WHERE datname LIKE 'sb_verify_%'`))
	remRoles = strings.TrimSpace(runExt("psql", "-h", "127.0.0.1", "-p", extPort, "-U", "extsuper", "-d", "postgres",
		"-X", "-At", "-c", `SELECT count(*) FROM pg_roles WHERE rolname LIKE 'sbv_%'`))
	if remDBs != "0" || remRoles != "0" {
		t.Fatalf("external failure path leaked residue: tempDBs=%s ephemeralRoles=%s", remDBs, remRoles)
	}

	// 4) External NOSUPERUSER CREATEDB role passes normal archive, and returns
	// honest StatusUnsupported when an untrusted extension is required.
	resLim := v.Verify(ctx, verifier.Input{
		CiphertextPath: artPath,
		SHA256Hex:      artSHA,
		Identity:       ageID,
		JobID:          103,
		VerifyMode:     "external",
		ExpectedTables: deps.TableCount,
		SourceTables:   srcTables,
		ManagedConns:   []*pgclient.ConnInfo{srcCI},
		ExternalTarget: &verifier.ExternalTarget{
			Name:              "live-ext-limited",
			Conn:              extLimitedCI,
			InstanceID:        instID,
			ClientBinOverride: pgBin,
		},
		Timeout: 60 * time.Second,
	})
	if resLim.Status != verifier.StatusVerified || resLim.RowsFound != 285 {
		t.Fatalf("external NOSUPERUSER verify failed: status=%q rows=%d detail=%s", resLim.Status, resLim.RowsFound, resLim.Detail)
	}

	// Non-superuser external target MUST refuse custom SQLChecks honestly (Codex P1-3).
	resLimSQL := v.Verify(ctx, verifier.Input{
		CiphertextPath: artPath,
		SHA256Hex:      artSHA,
		Identity:       ageID,
		JobID:          1030,
		VerifyMode:     "external",
		ExpectedTables: deps.TableCount,
		ManagedConns:   []*pgclient.ConnInfo{srcCI},
		ExternalTarget: &verifier.ExternalTarget{
			Name:              "live-ext-limited",
			Conn:              extLimitedCI,
			InstanceID:        instID,
			ClientBinOverride: pgBin,
		},
		SQLChecks: []verifier.SQLCheck{
			{Name: "accounts count", Expect: "truthy", SQL: "SELECT count(*) > 0 FROM public.accounts"},
		},
		Timeout: 60 * time.Second,
	})
	if resLimSQL.Status != verifier.StatusUnsupported || !strings.Contains(resLimSQL.Detail, "superuser") {
		t.Fatalf("expected StatusUnsupported for SQLChecks on non-superuser external target, got status=%q detail=%s",
			resLimSQL.Status, resLimSQL.Detail)
	}

	// Find an actual untrusted extension installed on this PG server (e.g. file_fdw/dblink/adminpack/pg_visibility).
	untrustedExt := ""
	for name, ea := range probeLim.Extensions {
		if !ea.Trusted {
			untrustedExt = name
			break
		}
	}
	if untrustedExt != "" {
		resUntrusted := v.Verify(ctx, verifier.Input{
			CiphertextPath:     artPath,
			SHA256Hex:          artSHA,
			Identity:           ageID,
			JobID:              104,
			VerifyMode:         "external",
			ExpectedTables:     deps.TableCount,
			ExpectedExtensions: []string{untrustedExt},
			ManagedConns:       []*pgclient.ConnInfo{srcCI},
			ExternalTarget: &verifier.ExternalTarget{
				Name:              "live-ext-limited",
				Conn:              extLimitedCI,
				InstanceID:        instID,
				ClientBinOverride: pgBin,
			},
			Timeout: 60 * time.Second,
		})
		if resUntrusted.Status != verifier.StatusUnsupported || !strings.Contains(resUntrusted.Detail, "untrusted") {
			t.Fatalf("expected StatusUnsupported for untrusted ext %q on non-superuser target, got status=%q detail=%s",
				untrustedExt, resUntrusted.Status, resUntrusted.Detail)
		}
	}

	// 5) Instance-scoped orphan sweep (SweepExternalResiduals).
	oldTS := time.Now().Add(-3 * time.Hour).Unix()
	freshTS := time.Now().Unix()
	agedMine := fmt.Sprintf("sb_verify_%s_55_%d_aabbcc", instID, oldTS)
	freshMine := fmt.Sprintf("sb_verify_%s_56_%d_ddeeff", instID, freshTS)
	agedOther := fmt.Sprintf("sb_verify_deadbeef_57_%d_112233", oldTS)
	for _, dbName := range []string{agedMine, freshMine, agedOther} {
		runExt("psql", "-h", "127.0.0.1", "-p", extPort, "-U", "extsuper", "-d", "postgres",
			"-X", "-v", "ON_ERROR_STOP=1", "-c", "CREATE DATABASE "+dbName)
	}

	dropped, err := verifier.SweepExternalResiduals(ctx, extSuperCI, instID, time.Hour)
	if err != nil {
		t.Fatalf("SweepExternalResiduals: %v", err)
	}
	if dropped != 1 {
		t.Fatalf("SweepExternalResiduals dropped %d DBs, want exactly 1 (%s)", dropped, agedMine)
	}
	remaining := runExt("psql", "-h", "127.0.0.1", "-p", extPort, "-U", "extsuper", "-d", "postgres",
		"-X", "-At", "-c", `SELECT datname FROM pg_database WHERE datname LIKE 'sb_verify_%' ORDER BY datname`)
	if strings.Contains(remaining, agedMine) || !strings.Contains(remaining, freshMine) || !strings.Contains(remaining, agedOther) {
		t.Fatalf("unexpected remaining DBs after sweep: %q", remaining)
	}
}
