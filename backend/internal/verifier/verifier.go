// Package verifier implements embedded restore verification (dev-plan
// Phase 6, ADR-004): a throwaway PostgreSQL instance is created inside the
// same process boundary (no Docker socket, no privileges, non-root), the
// committed backup artifact is hash-checked, DECRYPTED into a restricted
// temporary file, restored into the throwaway instance, and checked against
// the manifest's expected object set — all with bounded output, bounded
// time and confirmed cleanup.
//
// Trust boundary (ADR-004): the verifier runs as the same OS user as the
// application. This is a DEPLOYMENT constraint (no Docker socket needed),
// NOT a security sandbox: a verified dump can read any file the application
// can read. It only runs when the administrator explicitly enables it
// (SB_VERIFY_ENABLED) AND provides the age identity — a deliberate,
// auditable decision, never a default.
package verifier

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/pgclient"
)

// Status represents the outcome of a verification run.
type Status string

const (
	StatusVerified    Status = "verified"
	StatusFailed      Status = "failed"
	StatusUnsupported Status = "unsupported" // manifest requires extensions this PG build cannot provide
)

// Result captures the verification outcome for persistence.
type Result struct {
	Status        Status
	Detail        string
	TablesFound   int64
	RowsFound     int64
	Duration      time.Duration
	ErrorMessage  string
	ServerVersion string // version() of the verifier PG instance (profile evidence)
	Profile       string // explicit profile label (e.g. "embedded-local:19.0" or "external:17 (staging)")
	Report        *VerifyReport
}

// Pass returns true when the verification succeeded.
func (r Result) Pass() bool { return r.Status == StatusVerified }

// Config configures the verifier.
type Config struct {
	// PGBin is the directory containing PG server binaries.
	PGBin string
	// BaseDir is the parent directory for temporary instance data.
	BaseDir string
}

// Verifier manages embedded throwaway PostgreSQL instances.
type Verifier struct {
	pgBin   string
	baseDir string
}

// New creates a Verifier, checking that the required PG binaries exist.
func New(cfg Config) (*Verifier, error) {
	for _, bin := range []string{"initdb", "pg_ctl", "postgres", "pg_restore", "psql"} {
		if _, err := os.Stat(filepath.Join(cfg.PGBin, bin)); err != nil {
			return nil, fmt.Errorf("PG binary %s not found in %s: %w", bin, cfg.PGBin, err)
		}
	}
	if err := os.MkdirAll(cfg.BaseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create verifier base dir: %w", err)
	}
	return &Verifier{pgBin: cfg.PGBin, baseDir: cfg.BaseDir}, nil
}

// BaseDir returns the configured verification workspace directory.
func (v *Verifier) BaseDir() string { return v.baseDir }

// CleanupResidual removes leftover working directories from a previous
// crash (phase-5 review P1-06: startup recovery of verification residue).
// A residual data directory with a live postmaster.pid is stopped FIRST
// (its pg_ctl, bounded) — never deleted under a running instance. Errors
// are collected and returned; they never panic.
func (v *Verifier) CleanupResidual() error {
	entries, err := os.ReadDir(v.baseDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	env := minimalEnv(v.baseDir)
	var errs []error
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "fetch-") {
			if err := os.RemoveAll(filepath.Join(v.baseDir, name)); err != nil {
				errs = append(errs, fmt.Errorf("remove residual fetch %s: %w", name, err))
			}
			continue
		}
		if !strings.HasPrefix(name, "verify-") {
			continue
		}
		dir := filepath.Join(v.baseDir, name)
		pidFile := filepath.Join(dir, "pgdata", "postmaster.pid")
		if postmasterPresent(filepath.Dir(pidFile)) {
			// A previous instance survived its process: stop it with a
			// bounded, run-independent context before touching the files.
			stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if warn := v.stopConfirmed(stopCtx, env, filepath.Join(dir, "pgdata")); warn != "" {
				errs = append(errs, fmt.Errorf("residual %s: %s; directory PRESERVED", name, warn))
				cancel()
				continue
			}
			cancel()
		}
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("remove residual %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// Input describes one verification run. The ciphertext is hash-checked
// BEFORE decryption, so the verification covers exactly the committed
// bytes; the manifest facts (expected tables/extensions) come from the
// same backup run (phase-5 review P1-05/P1-08).
type Input struct {
	// CiphertextPath is the age-encrypted artifact (the committed staging file).
	CiphertextPath string
	// SHA256Hex is the expected SHA-256 of the CIPHERTEXT.
	SHA256Hex string
	// Identity is the age identity (PEM text). Empty identity is a
	// configuration error — verification never silently skips decryption.
	Identity string
	// ExpectedTables is the manifest's dump-time user-table count; -1 when
	// the manifest predates the field and the count is unknown.
	ExpectedTables int64
	// ExpectedExtensions lists extension names the manifest recorded.
	ExpectedExtensions []string
	// Platform is the detected database platform ("supabase", "generic", ...).
	Platform string
	// SourceMajor is the source PostgreSQL major version when known (0 = unknown).
	SourceMajor int
	// MinRestoreMajor is the minimum PostgreSQL major version declared by the
	// manifest (e.g., 16 for custom compression, 18 for --statistics, 19 for PG 19).
	MinRestoreMajor int
	// ClientMajor is the pg_dump major version used to create the archive (0 = unknown).
	ClientMajor int
	// StandardConformingStrings is the source database's GUC value ("on"/"off") when recorded.
	StandardConformingStrings string
	// Roles lists dependency roles from the manifest; non-system roles are
	// pre-created NOLOGIN NOSUPERUSER before pg_restore so ACL grants succeed.
	Roles []string
	// SourcePhysicalBytes is the source database's pg_database_size at dump time
	// (0 = unknown), used to size the pre-restore disk budget accurately (Pi P1-3).
	SourcePhysicalBytes int64
	// HasLargeObjects / HasForeignTables mirror manifest.Dependencies flags.
	HasLargeObjects  bool
	HasForeignTables bool
	// SourceTables holds per-table catalog metadata recorded at backup time
	// (used for silent-empty-table detection and row-count context).
	SourceTables []SourceTableBaseline
	// SQLChecks holds optional per-database read-only SQL verification assertions.
	SQLChecks []SQLCheck
	// JobID identifies the backup job being verified (used to scope external temp DB names).
	JobID int64
	// VerifyMode controls embedded vs external routing ("auto" | "embedded" | "external").
	VerifyMode string
	// ExternalTarget configures the external PostgreSQL verifier target (per-DB or global fallback).
	ExternalTarget *ExternalTarget
	// ExpectedExtensionVersions maps extension name -> version recorded in the manifest
	// (used for TimescaleDB exact-version compatibility checks).
	ExpectedExtensionVersions map[string]string
	// ManagedConns lists all active managed databases for anti-self-target checks.
	ManagedConns []*pgclient.ConnInfo
	// ArchiveFormat identifies the ciphertext payload layout ("custom" | "directory_tar").
	ArchiveFormat string
	// RestoreJobs configures parallel pg_restore --jobs=N (1..8; forced 1 for TimescaleDB).
	RestoreJobs int
	// ExcludedDataTables lists lowercase schema.table entries whose data was
	// intentionally excluded via pg_dump --exclude-table-data (marked
	// status="data_excluded" instead of empty_violation during deep verify).
	ExcludedDataTables []string
	// Timeout bounds the entire verification (wall time).
	Timeout time.Duration
}

// Verify runs the full restore-verification cycle:
//
//	ciphertext hash → age decrypt (restricted temp) → initdb →
//	pg_ctl start (Unix socket only) → extension availability check →
//	pg_restore --exit-on-error → expected-object-set check →
//	pg_ctl stop (confirmed) → cleanup
//
// The deferred cleanup stops the throwaway instance on EVERY exit path
// after a successful start — restore failures, extension mismatches and
// canceled contexts included (review round-2 R2-P1-01: the old deferred
// stop must never regress away). When the instance cannot be confirmed
// stopped, the working directory is PRESERVED (never deleted under a
// possibly-running postgres) and the failure is reported in the result.
func (v *Verifier) Verify(ctx context.Context, input Input) (res Result) {
	start := time.Now()
	fail := func(status Status, format string, args ...any) Result {
		msg := fmt.Sprintf(format, args...)
		return Result{Status: status, Detail: msg, ErrorMessage: msg, Duration: time.Since(start)}
	}

	if input.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, input.Timeout)
		defer cancel()
	}
	if ctx.Err() != nil {
		return fail(StatusFailed, "context canceled before start: %v", ctx.Err())
	}
	if input.Identity == "" {
		return fail(StatusFailed, "no age identity configured — automatic restore verification requires it (see ADR-004 enablement)")
	}
	if input.CiphertextPath == "" {
		return fail(StatusFailed, "no ciphertext path provided")
	}

	mode := strings.TrimSpace(input.VerifyMode)
	if mode == "" {
		mode = "auto"
	}
	if mode == "external" && input.ExternalTarget == nil {
		return fail(StatusUnsupported, "external verification mode requested but no external verification target is configured")
	}

	// 0) Fast pre-initdb major-version, PG 19 scs=off, & zero-initdb .control
	// compatibility check (Pi P2-3, P0-1, P1-7; Codex P2-4): in `auto` mode,
	// stay on embedded PG whenever compatible and route to ExternalTarget only
	// when embedded cannot satisfy version/scs/extension/TimescaleDB requirements;
	// explicit `external` mode always routes to ExternalTarget.
	willRunExternal := mode == "external"
	reqMajor := max(input.SourceMajor, input.MinRestoreMajor)
	binMajor := v.binaryMajor(ctx, minimalEnv(v.baseDir))
	embeddedIncompat := ""
	if binMajor > 0 {
		if reqMajor > 0 && reqMajor > binMajor {
			embeddedIncompat = fmt.Sprintf("embedded PG %d cannot verify archive requiring PostgreSQL >= %d", binMajor, reqMajor)
		} else if binMajor >= 19 && strings.EqualFold(strings.TrimSpace(input.StandardConformingStrings), "off") &&
			input.ClientMajor > 0 && input.ClientMajor < 19 {
			embeddedIncompat = fmt.Sprintf(
				"embedded PG %d permanently enforces standard_conforming_strings=on and cannot safely verify an archive dumped by pg_dump %d from a server with standard_conforming_strings=off; re-dump with pg_dump >= 19 or set standard_conforming_strings=on",
				binMajor, input.ClientMajor)
		}
	}
	if embeddedIncompat != "" {
		if mode == "embedded" || input.ExternalTarget == nil {
			return fail(StatusUnsupported, "%s", embeddedIncompat)
		}
		willRunExternal = true
	}

	availExts := EmbeddedAvailableExtensions(v.pgBin)
	if !willRunExternal && mode == "auto" && input.ExternalTarget != nil {
		for _, ext := range input.ExpectedExtensions {
			e := strings.TrimSpace(ext)
			if e == "timescaledb" || (availExts != nil && !availExts[e]) {
				willRunExternal = true
				break
			}
		}
	}

	// One working directory holding everything (pgdata, socket dir,
	// plaintext) so cleanup and residual recovery have a single target.
	workDir, err := os.MkdirTemp(v.baseDir, "verify-*")
	if err != nil {
		return fail(StatusFailed, "create verify workdir: %v", err)
	}
	dataDir := filepath.Join(workDir, "pgdata")
	sockDir := filepath.Join(workDir, "pgsock")
	fallbackSockDir := ""
	plainPath := filepath.Join(workDir, "plaintext.dump")

	// Cleanup on every exit path. Order: stop the instance FIRST (with its
	// own bounded context, independent of the run context that may already
	// be canceled), remove the plaintext next, then the workdir (and any
	// fallback socket dir). If the stop cannot be confirmed, PRESERVE the
	// directory AND socket dir as recovery evidence — never delete files
	// under a possibly-running postgres.
	env := minimalEnv(workDir)
	pgStarted := false
	preserveWorkDir := false
	defer func() {
		if pgStarted {
			stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer stopCancel()
			if warn := v.stopConfirmed(stopCtx, env, dataDir); warn != "" {
				preserveWorkDir = true
				res.Detail = joinDetail(res.Detail, warn+"; work directory PRESERVED for manual cleanup: "+workDir)
				if res.Status == StatusVerified {
					// A verified restore whose instance could not be
					// confirmed stopped is NOT a clean verification.
					res.Status = StatusFailed
					res.ErrorMessage = res.Detail
				}
				return // keep both workdir and fallbackSockDir untouched
			}
		}
		_ = os.RemoveAll(plainPath)
		if preserveWorkDir {
			if fallbackSockDir != "" {
				_ = os.RemoveAll(fallbackSockDir)
			}
			v.prunePreservedDiagnostics(3, workDir)
			return // keep the evidence (start failure or unconfirmed stop)
		}
		if fallbackSockDir != "" {
			_ = os.RemoveAll(fallbackSockDir)
		}
		os.RemoveAll(workDir)
	}()

	// 1) Ciphertext integrity (covers the exact committed bytes; this is
	// error detection, not a signature).
	if err := hashFile(ctx, input.CiphertextPath, input.SHA256Hex); err != nil {
		return fail(StatusFailed, "ciphertext check: %v", err)
	}
	// 2) Disk budget (phase-5 review P1-06, Pi P1-3): external runs only need
	// room for the decrypted plaintext dump locally; embedded runs also need
	// space for the local throwaway PG data directory.
	if willRunExternal {
		if err := checkExternalDiskBudget(v.baseDir, input.CiphertextPath); err != nil {
			return fail(StatusFailed, "disk budget: %v", err)
		}
	} else {
		if err := checkDiskBudget(v.baseDir, input.CiphertextPath, input.SourcePhysicalBytes); err != nil {
			return fail(StatusFailed, "disk budget: %v", err)
		}
	}

	// 3) Decrypt ONCE into the restricted temp path (0600 file for custom -Fc,
	// or zero-trust validated 0700/0600 dumpdir for directory_tar -Fd; Pi P0-1, P1-7).
	isDirArchive := input.ArchiveFormat == "directory_tar" || strings.HasSuffix(input.CiphertextPath, ".dir.tar.age")
	if isDirArchive {
		plainPath = filepath.Join(workDir, "dumpdir")
		if err := extractDirectoryTarArchive(ctx, input.Identity, input.CiphertextPath, plainPath, 0); err != nil {
			return fail(StatusFailed, "age decrypt / directory tar extract: %v", err)
		}
	} else {
		if err := decryptToFile(ctx, input.Identity, input.CiphertextPath, plainPath); err != nil {
			return fail(StatusFailed, "age decrypt: %v", err)
		}
	}

	// 3b) Parse archive TOC ONCE via `pg_restore --list` before initdb/routing so
	// both embedded dynamic preload and auto->external routing see the full union
	// of manifest + TOC extensions without a second decrypt or initdb (Pi P1-7).
	// Uses a 16 MiB non-truncating output cap so large catalogs never silently
	// drop TOC entries or bypass EVENT TRIGGER filtering (Codex P1-1, P2-2).
	var parsedTOC *ParsedTOC
	tocRaw, tocErr := v.runOutputStrict(ctx, env, maxStructuredOutputBytes, "pg_restore", "--list", plainPath)
	if errors.Is(tocErr, errOutputTruncated) {
		return fail(StatusFailed, "archive TOC exceeded %d bytes safety limit; refusing to restore without complete TOC filtering", maxStructuredOutputBytes)
	}
	if tocErr == nil {
		parsedTOC = ParseTOC(tocRaw)
	}
	allExts := unionExtensions(input.ExpectedExtensions, parsedTOC)
	hasTimescale := false
	for _, ext := range allExts {
		if strings.TrimSpace(ext) == "timescaledb" {
			hasTimescale = true
			break
		}
	}

	if !willRunExternal && mode == "auto" && input.ExternalTarget != nil {
		if hasTimescale {
			willRunExternal = true
		} else if availExts != nil {
			for _, ext := range allExts {
				if !availExts[strings.TrimSpace(ext)] {
					willRunExternal = true
					break
				}
			}
		}
	}
	if willRunExternal {
		return v.verifyExternalWithPlaintext(ctx, start, input, workDir, plainPath, parsedTOC, tocRaw, *input.ExternalTarget)
	}
	if hasTimescale {
		return fail(StatusUnsupported,
			"embedded PostgreSQL verifier does not support TimescaleDB pre/post_restore hooks; configure a superuser External Verification Target")
	}

	// Embedded PostgreSQL path: prepare dataDir and short unix socket path.
	sockDirPrepared := false
	// Unix-domain sockets are capped at 107 bytes INCLUDING the socket name
	// postgres creates (.s.PGSQL.5432) — a deeply nested base directory
	// would make every verification fail at startup. Fall back to a short
	// temp-dir socket location when the natural path cannot fit.
	if len(sockDir)+len("/.s.PGSQL.5432") > 100 {
		fallback, ferr := os.MkdirTemp("", "sbv-sock-")
		if ferr != nil {
			return fail(StatusFailed, "socket path %s exceeds the 107-byte unix-socket limit and the short-path fallback failed: %v", sockDir, ferr)
		}
		sockDir = fallback
		fallbackSockDir = fallback
		sockDirPrepared = true
	}
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		return fail(StatusFailed, "create %s: %v", dataDir, err)
	}
	if !sockDirPrepared {
		if err := os.Mkdir(sockDir, 0o700); err != nil {
			return fail(StatusFailed, "create %s: %v", sockDir, err)
		}
	}

	preloadLibs, preloadGUCs := resolvePreloadOptions(ctx, v.pgBin, env, allExts)
	pgOpts := fmt.Sprintf(
		"-c listen_addresses= -c unix_socket_directories='%s' -c fsync=off -c synchronous_commit=off",
		strings.ReplaceAll(sockDir, "'", "''"))
	if len(preloadLibs) > 0 {
		pgOpts += fmt.Sprintf(" -c shared_preload_libraries='%s'", strings.Join(preloadLibs, ","))
		for _, guc := range preloadGUCs {
			pgOpts += " -c " + guc
		}
	}
	connStr := fmt.Sprintf("host=%s user=verifier dbname=postgres", pgclient.QuoteConninfo(sockDir))

	// 4) initdb (PG 18+ enables data checksums by default; disable on the
	// throwaway fsync=off verification cluster to avoid wasted CPU — Pi P2-6).
	initArgs := []string{"-D", dataDir, "-A", "trust", "-U", "verifier"}
	if binMajor >= 18 {
		initArgs = append(initArgs, "--no-data-checksums")
	}
	if err := v.run(ctx, env, "initdb", initArgs...); err != nil {
		return fail(StatusFailed, "initdb: %v", err)
	}

	// 5) start PG (Unix socket only), bounded start window. From here on the
	// deferred cleanup owns stopping the instance on every path. A FAILED
	// start does NOT mean postgres is down: pg_ctl -w can have forked the
	// postmaster and written the PID file before its wait timed out — so the
	// cleanup responsibility begins at the START ATTEMPT, conditioned on the
	// PID marker, never on the command's exit code (round-3 R2-P1-01).
	pgCtlCtx, pgCtlCancel := context.WithTimeout(ctx, 30*time.Second)
	err = v.run(pgCtlCtx, env, "pg_ctl",
		"-D", dataDir, "-l", filepath.Join(dataDir, "pg.log"),
		"-o", pgOpts, "-w", "start")
	pgCtlCancel()
	if err != nil {
		if !postmasterPresent(dataDir) {
			// No live instance: still preserve the workdir — the server log
			// is the ONLY way anyone can diagnose a start failure — and
			// surface its tail in the result (review round-3 evidence).
			preserveWorkDir = true
			res := fail(StatusFailed, "pg_ctl start: %v; work directory PRESERVED for diagnosis: %s", err, workDir)
			res.Detail += "; pg.log tail: " + v.logTail(dataDir)
			return res
		}
		// The postmaster exists despite the reported failure: hand it to the
		// deferred cleanup and report the anomaly honestly.
		pgStarted = true
		return fail(StatusFailed, "pg_ctl start reported failure but a postmaster is running (PID marker present); the instance will be stopped during cleanup: %v", err)
	}
	pgStarted = true

	// 5b) Major-version & PG 19 compatibility check fallback (when postgres
	// --version was unavailable, e.g. stubbed test binaries).
	if reqMajor > 0 || strings.EqualFold(strings.TrimSpace(input.StandardConformingStrings), "off") {
		if embMajor := v.embeddedMajor(ctx, env, sockDir); embMajor > 0 {
			if reqMajor > 0 && reqMajor > embMajor {
				return fail(StatusUnsupported,
					"embedded PG %d cannot verify archive requiring PostgreSQL >= %d", embMajor, reqMajor)
			}
			if embMajor >= 19 && strings.EqualFold(strings.TrimSpace(input.StandardConformingStrings), "off") &&
				input.ClientMajor > 0 && input.ClientMajor < 19 {
				return fail(StatusUnsupported,
					"embedded PG %d permanently enforces standard_conforming_strings=on and cannot safely verify an archive dumped by pg_dump %d from a server with standard_conforming_strings=off; re-dump with pg_dump >= 19 or set standard_conforming_strings=on",
					embMajor, input.ClientMajor)
			}
		}
	}

	// 6) Extension availability — BEFORE restoring: a manifest requiring
	// extensions this PG build cannot provide is 'unsupported', not a
	// restore failure (P1-08 classification).
	if len(input.ExpectedExtensions) > 0 {
		missing, err := v.missingExtensions(ctx, env, sockDir, input.ExpectedExtensions)
		if err != nil {
			return fail(StatusFailed, "extension availability check: %v", err)
		}
		if len(missing) > 0 {
			hint := ""
			if input.ExternalTarget == nil {
				hint = " (configure an External Verification Target or build the full SupaCove image with PG_EXTRA_EXTS)"
			}
			return fail(StatusUnsupported,
				"embedded PG instance cannot provide required extensions: %s%s", strings.Join(missing, ", "), hint)
		}
	}

	// 6b) Pre-create non-system dependency roles (NOLOGIN NOSUPERUSER) so
	// ACL grants on objects succeed cleanly inside the throwaway cluster (Pi P1-2).
	if len(input.Roles) > 0 {
		if err := v.precreateRoles(ctx, env, sockDir, input.Roles); err != nil {
			return fail(StatusFailed, "pre-create roles: %v", err)
		}
	}

	// 7) Reuse the archive TOC parsed in step 3b (snapshot-consistent object
	// baseline + EVENT TRIGGER / SHELL stripping + strict Supabase ACL filtering;
	// Pi P0-1, P1-1, P2-3; Codex P1-1), then run `pg_restore --exit-on-error --no-owner`.
	var skippedTOC int
	var skippedUnsafeTOC int
	restoreArgs := []string{"--dbname=" + connStr, "--exit-on-error", "--no-owner", "--no-tablespaces"}
	if isDirArchive {
		restoreArgs = append(restoreArgs, "--format=directory")
	}
	if input.RestoreJobs > 1 && !hasTimescale {
		jobs := min(input.RestoreJobs, 8)
		restoreArgs = append(restoreArgs, "--jobs="+strconv.Itoa(jobs))
	}
	if tocErr != nil {
		if input.Platform == "supabase" {
			return fail(StatusFailed, "supabase TOC filter: %v", tocErr)
		}
		// Non-Supabase: let the actual pg_restore invocation below surface the
		// canonical archive error (also keeps fault-injection stub tests consistent).
	} else if parsedTOC != nil && parsedTOC.Parsed {
		filtered, skippedSupa, skippedUnsafe := FilterRestoreTOC(parsedTOC, tocRaw, input.Platform == "supabase")
		filtered, skippedPublic := FilterPublicSchemaTOC(parsedTOC, filtered)
		skippedTOC = skippedSupa
		skippedUnsafeTOC = skippedUnsafe
		if skippedSupa > 0 || skippedUnsafe > 0 || skippedPublic > 0 {
			tocPath := filepath.Join(workDir, "restore.toc")
			if werr := os.WriteFile(tocPath, []byte(filtered), 0o600); werr != nil {
				return fail(StatusFailed, "restore TOC filter: %v", werr)
			}
			restoreArgs = append(restoreArgs, "--use-list="+tocPath)
		}
	} else {
		// Line-level safety fallback when TOC contained an exotic descriptor
		// (Codex Review P1-1): still strip any EVENT TRIGGER / SHELL entries.
		filtered, skippedUnsafe := StripUnsafeTOCLines(tocRaw)
		skippedUnsafeTOC = skippedUnsafe
		if skippedUnsafe > 0 {
			tocPath := filepath.Join(workDir, "restore.toc")
			if werr := os.WriteFile(tocPath, []byte(filtered), 0o600); werr != nil {
				return fail(StatusFailed, "restore TOC filter: %v", werr)
			}
			restoreArgs = append(restoreArgs, "--use-list="+tocPath)
		}
	}
	restoreArgs = append(restoreArgs, plainPath)
	if err := v.run(ctx, env, "pg_restore", restoreArgs...); err != nil {
		return fail(StatusFailed, "pg_restore: %v (target may be partially restored; instance is discarded)", err)
	}

	// 8) Expected-object-set, row-level & custom SQL verification:
	// First keep the legacy table-count & installed-extension baseline checks,
	// then run deep catalog inventory, bounded per-table row verification,
	// silent-empty-table detection, and sandboxed read-only SQL checks.
	tables, err := v.countTables(ctx, env, sockDir)
	if err != nil {
		return fail(StatusFailed, "consistency check: %v", err)
	}
	if input.ExpectedTables >= 0 && tables != input.ExpectedTables {
		return fail(StatusFailed,
			"object-set mismatch: manifest declares %d user tables, restore produced %d",
			input.ExpectedTables, tables)
	}
	extInstalled := len(input.ExpectedExtensions)
	if len(input.ExpectedExtensions) > 0 {
		missing, err := v.missingInstalledExtensions(ctx, env, sockDir, input.ExpectedExtensions)
		if err != nil {
			return fail(StatusFailed, "extension presence check: %v", err)
		}
		if len(missing) > 0 {
			return fail(StatusFailed, "extensions missing after restore: %s", strings.Join(missing, ", "))
		}
	}

	cat, err := v.collectRestoredCatalog(ctx, env, sockDir)
	if err != nil {
		return fail(StatusFailed, "deep catalog audit: %v", err)
	}
	// Strip superuser ownership from restored objects and provision unprivileged
	// sb_verify_reader BEFORE any table row scans or custom SQL assertions so
	// neither ON SELECT rules nor views/SECURITY DEFINER functions can escalate
	// to superuser (Pi Review P0-1, P1-2, P1-3).
	if len(cat.tables) > 0 || len(input.SQLChecks) > 0 {
		if err := v.hardenRestoredSandbox(ctx, env, sockDir); err != nil {
			return fail(StatusFailed, "harden read-only verification sandbox: %v", err)
		}
	}
	rowAudit, err := v.collectRestoredRowCounts(ctx, env, sockDir)
	if err != nil {
		return fail(StatusFailed, "row-count audit: %v", err)
	}
	var sqlResults []SQLCheckResult
	if len(input.SQLChecks) > 0 {
		sqlResults, err = v.runSQLChecks(ctx, env, sockDir, input.SQLChecks)
		if err != nil {
			return fail(StatusFailed, "custom SQL checks: %v", err)
		}
	}

	report, deepFailures := evaluateDeepChecks(parsedTOC, skippedTOC, cat, rowAudit, input, extInstalled, sqlResults)
	report.VerifierMode = "embedded"
	report.PreloadedLibraries = preloadLibs
	if skippedUnsafeTOC > 0 {
		report.ChecksSkipped = append(report.ChecksSkipped, "event_trigger")
		report.Warnings = append(report.Warnings, fmt.Sprintf("stripped %d EVENT TRIGGER / SHELL TOC entr(y/ies) during restore verification for safety", skippedUnsafeTOC))
	}
	if !report.TOCParsed && report.Objects.TablesRestored == 0 && tables > 0 {
		report.Objects.TablesRestored = int(tables)
	}
	serverVersion := v.serverVersion(ctx, env, sockDir)
	profile := ProfileName(serverVersion)
	if len(deepFailures) > 0 {
		msg := strings.Join(deepFailures, "; ")
		return Result{
			Status:        StatusFailed,
			Detail:        msg,
			ErrorMessage:  msg,
			TablesFound:   tables,
			RowsFound:     report.Rows.TotalRestored,
			Duration:      time.Since(start),
			ServerVersion: serverVersion,
			Profile:       profile,
			Report:        report,
		}
	}

	// The deferred cleanup stops the instance; a failure there downgrades
	// the result and preserves the workdir (see the deferred func above).
	res = Result{
		Status:        StatusVerified,
		TablesFound:   tables,
		RowsFound:     report.Rows.TotalRestored,
		Duration:      time.Since(start),
		ServerVersion: serverVersion,
		Profile:       profile,
		Detail:        verifiedDetail(input, tables, serverVersion, report),
		Report:        report,
	}
	return res
}

// verifiedDetail states EXACTLY what was proven without overclaiming.
func verifiedDetail(input Input, tables int64, serverVersion string, rep *VerifyReport) string {
	var parts []string
	if rep != nil && rep.TOCParsed {
		parts = append(parts, fmt.Sprintf("archive TOC matched (%d/%d tables, %d/%d views, %d/%d matviews, %d/%d sequences, %d indexes [%d invalid], %d/%d triggers, %d/%d routines)",
			rep.Objects.TablesRestored, rep.Objects.TablesExpected,
			rep.Objects.ViewsRestored, rep.Objects.ViewsExpected,
			rep.Objects.MatViewsRestored, rep.Objects.MatViewsExpected,
			rep.Objects.SequencesRestored, rep.Objects.SequencesExpected,
			rep.Objects.IndexesRestored, rep.Objects.InvalidIndexes,
			rep.Objects.TriggersRestored, rep.Objects.TriggersExpected,
			rep.Objects.RoutinesRestored, rep.Objects.RoutinesExpected))
		if len(input.ExpectedExtensions) > 0 {
			parts = append(parts, fmt.Sprintf("%d declared extensions present", len(input.ExpectedExtensions)))
		}
		if rep.Rows.ExactCountedTables > 0 || rep.Rows.StatCountedTables > 0 {
			parts = append(parts, fmt.Sprintf("%d rows verified across %d exact + %d stat-audited physical tables",
				rep.Rows.TotalRestored, rep.Rows.ExactCountedTables, rep.Rows.StatCountedTables))
		}
		if rep.Objects.LargeObjectsExpected > 0 || rep.Objects.LargeObjectsRestored > 0 {
			parts = append(parts, fmt.Sprintf("%d large objects", rep.Objects.LargeObjectsRestored))
		}
		if len(rep.SQLChecks) > 0 {
			parts = append(parts, fmt.Sprintf("%d/%d custom SQL checks passed", len(rep.SQLChecks), len(rep.SQLChecks)))
		}
	} else if input.ExpectedTables >= 0 {
		s := fmt.Sprintf("manifest-declared table count matched (%d user tables)", input.ExpectedTables)
		if len(input.ExpectedExtensions) > 0 {
			s += fmt.Sprintf(" and %d declared extensions present", len(input.ExpectedExtensions))
		}
		s += "; archive TOC object names unavailable (fallback mode)"
		parts = append(parts, s)
	} else {
		parts = append(parts, fmt.Sprintf("pg_restore completed without SQL errors; %d user tables restored; table-count cross-check unavailable (legacy manifest)", tables))
	}
	if rep != nil && len(rep.PreloadedLibraries) > 0 {
		parts = append(parts, "preloaded "+strings.Join(rep.PreloadedLibraries, ","))
	}
	if len(input.Roles) > 0 {
		parts = append(parts, "manifest dependency roles pre-created as NOLOGIN NOSUPERUSER")
	}
	return fmt.Sprintf("restored into embedded PostgreSQL (%s): %s", ProfileName(serverVersion), strings.Join(parts, "; "))
}

// joinDetail appends an annotation to a detail string.
func joinDetail(detail, annotation string) string {
	if detail == "" {
		return annotation
	}
	return detail + "; " + annotation
}

// checkDiskBudget refuses to start when free space on the verifier base
// directory cannot cover the restore peak: the plaintext dump plus a PG data
// directory of ~1.5× source physical size (or >= 2× ciphertext when physical
// size is unknown) plus a 256 MiB floor margin (Pi Review P1-3).
func checkDiskBudget(baseDir, ciphertextPath string, sourcePhysicalBytes int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(baseDir, &st); err != nil {
		return err
	}
	if st.Bsize <= 0 {
		return fmt.Errorf("statfs reported non-positive block size %d", st.Bsize)
	}
	free := st.Bavail * uint64(st.Bsize)
	info, err := os.Stat(ciphertextPath)
	if err != nil {
		return err
	}
	size := info.Size()
	if size < 0 {
		return fmt.Errorf("artifact size %d is negative", size)
	}
	need := uint64(size)*2 + 256<<20
	if sourcePhysicalBytes > 0 {
		physNeed := uint64(sourcePhysicalBytes) + uint64(sourcePhysicalBytes)/2 + 256<<20
		if physNeed > need {
			need = physNeed
		}
	}
	if free < need {
		return fmt.Errorf("insufficient free space for verification: %d bytes available, need ~%d (plaintext + throwaway instance)", free, need)
	}
	return nil
}

// ProfileName derives the persisted verify_profile label: the embedded
// profile (local throwaway instance) plus the server major it ran on.
func ProfileName(serverVersion string) string {
	ver := strings.TrimSpace(serverVersion)
	if ver == "" {
		return "embedded-local:unknown"
	}
	fields := strings.Fields(ver)
	if len(fields) >= 2 {
		return "embedded-local:" + fields[1]
	}
	return "embedded-local:" + ver
}

// stopConfirmed stops the throwaway instance and confirms it is gone.
// Idempotent: an instance that is already down (no postmaster.pid) is a
// no-op success, so the deferred cleanup and any explicit stop compose.
func (v *Verifier) stopConfirmed(ctx context.Context, env []string, dataDir string) string {
	pidFile := filepath.Join(dataDir, "postmaster.pid")
	if !postmasterPresent(filepath.Dir(pidFile)) {
		return "" // already stopped (or never started)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	err := v.run(stopCtx, env, "pg_ctl", "-D", dataDir, "-m", "fast", "-w", "stop")
	cancel()
	if err == nil && !postmasterPresent(filepath.Dir(pidFile)) {
		return ""
	}
	// Escalate once; then report honestly and preserve the evidence.
	escCtx, escCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	err = v.run(escCtx, env, "pg_ctl", "-D", dataDir, "-m", "immediate", "-w", "stop")
	escCancel()
	if postmasterPresent(filepath.Dir(pidFile)) {
		msg := "WARNING: embedded postgres could not be confirmed stopped (postmaster.pid still present)"
		if err != nil {
			// The escalation outcome rides along: the verdict is the
			// postmaster check, but the stop error must not be dropped.
			msg += fmt.Sprintf("; immediate stop failed: %v", err)
		}
		return msg
	}
	return ""
}

// logTail returns the tail of the throwaway instance's server log for
// failure diagnostics (bounded, redaction not needed: the log contains no
// secrets — the instance is trust-authenticated local-only).
func (v *Verifier) logTail(dataDir string) string {
	b, err := os.ReadFile(filepath.Join(dataDir, "pg.log"))
	if err != nil {
		return "(pg.log unreadable: " + err.Error() + ")"
	}
	const tail = 800
	s := string(b)
	if len(s) > tail {
		s = s[len(s)-tail:]
	}
	return strings.TrimSpace(s)
}

// stalePIDGrace is the minimum age of a postmaster.pid before an ESRCH PID
// probe can classify it as stale, protecting freshly created / half-written
// lock files during PostgreSQL startup.
const stalePIDGrace = 10 * time.Second

// postmasterPresent reports whether a live postmaster may still own dataDir.
// Conservative by default: any stat error other than ENOENT, a freshly written
// lock file, an empty/unparseable PID, or EPERM from kill(pid, 0) is treated
// as PRESENT. Only a lock file older than stalePIDGrace whose parsed PID
// definitively returns ESRCH (no such process) is classified as stale.
func postmasterPresent(dataDir string) bool {
	pidPath := filepath.Join(dataDir, "postmaster.pid")
	st, err := os.Stat(pidPath)
	if err != nil {
		return !os.IsNotExist(err)
	}
	if time.Since(st.ModTime()) < stalePIDGrace {
		return true
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return true
	}
	firstLine, _, _ := strings.Cut(string(raw), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(firstLine))
	if err != nil || pid <= 0 {
		return true
	}
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return false // definitively dead stale postmaster.pid
	}
	return true
}

func (v *Verifier) prunePreservedDiagnostics(keep int, excludeDir string) {
	entries, err := os.ReadDir(v.baseDir)
	if err != nil {
		return
	}
	type diagDir struct {
		path  string
		mtime time.Time
	}
	var dirs []diagDir
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "verify-") {
			continue
		}
		p := filepath.Join(v.baseDir, e.Name())
		if p == excludeDir || postmasterPresent(filepath.Join(p, "pgdata")) {
			continue
		}
		if info, ierr := e.Info(); ierr == nil {
			dirs = append(dirs, diagDir{path: p, mtime: info.ModTime()})
		}
	}
	if len(dirs) <= keep {
		return
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mtime.After(dirs[j].mtime) })
	for _, d := range dirs[keep:] {
		_ = os.RemoveAll(d.path)
	}
}

var postgresVersionRe = regexp.MustCompile(`postgres \(PostgreSQL\) (\d+)`)

// binaryMajor probes `postgres --version` before initdb to detect the embedded
// server major version without paying cluster initialization cost. Returns 0
// when unrecognized (e.g. test stubs).
func (v *Verifier) binaryMajor(ctx context.Context, env []string) int {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := v.runOutput(probeCtx, env, "postgres", "--version")
	if err != nil {
		return 0
	}
	m := postgresVersionRe.FindStringSubmatch(out)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// precreateRoles creates non-system dependency roles as NOLOGIN NOSUPERUSER in
// the throwaway cluster so ACL GRANT statements in the dump do not fail.
func (v *Verifier) precreateRoles(ctx context.Context, env []string, sockDir string, roles []string) error {
	var stmts []string
	seen := make(map[string]struct{}, len(roles))
	for _, raw := range roles {
		role := strings.TrimSpace(raw)
		if role == "" || len(role) > 128 {
			continue
		}
		if strings.EqualFold(role, "verifier") ||
			strings.EqualFold(role, "PUBLIC") ||
			strings.HasPrefix(strings.ToLower(role), "pg_") ||
			strings.HasPrefix(strings.ToLower(role), "sb_verify_") {
			continue
		}
		if strings.ContainsAny(role, "\x00\r\n") {
			continue
		}
		if _, dup := seen[role]; dup {
			continue
		}
		seen[role] = struct{}{}
		lit := "'" + strings.ReplaceAll(role, "'", "''") + "'"
		stmts = append(stmts, fmt.Sprintf(
			"IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) THEN EXECUTE format('CREATE ROLE %%I NOLOGIN NOSUPERUSER', %s); END IF;",
			lit, lit))
	}
	if len(stmts) == 0 {
		return nil
	}
	// Use a random dollar-quote delimiter that cannot appear inside any role
	// name (a valid quoted role name could contain "$$").
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tag := "$sb_roles_" + hex.EncodeToString(rnd[:]) + "$"
	body := strings.Join(stmts, " ")
	for strings.Contains(body, tag) {
		_, _ = rand.Read(rnd[:])
		tag = "$sb_roles_" + hex.EncodeToString(rnd[:]) + "$"
	}
	sqlText := "DO " + tag + " BEGIN " + body + " END " + tag + ";"
	return v.run(ctx, env, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1", "-q",
		"-c", sqlText)
}

func (v *Verifier) embeddedMajor(ctx context.Context, env []string, sockDir string) int {
	out, err := v.runOutput(ctx, env, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres", "-X", "-At", "-c",
		`SELECT current_setting('server_version_num')::int / 10000`)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n
}

// hashFile streams the file and compares it to the expected hex digest,
// observing the context so a shutdown/timeout cuts the read short.
func hashFile(ctx context.Context, path, wantHex string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if err := copyWithContext(ctx, h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != wantHex {
		return fmt.Errorf("sha256 mismatch (want %s, got %s)", wantHex, got)
	}
	return nil
}

// copyWithContext copies in bounded chunks, checking the context between
// chunks so large artifacts cannot outlive their budget (review round-2
// P1-06: file copies must observe the wall-time/Stop limits).
func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("canceled during copy: %w", err)
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// decryptToFile writes the plaintext dump at 0600 inside the restricted
// workdir (the process umask is not relied on; the mode is explicit).
//
// Cancellation is REAL, not an abandoned wait (round-3 R3-P1-01): a
// watchdog closes the source and destination files when the context is
// done, which unblocks age's reads/writes; the caller then JOINS the
// decryption (the function returns only after DecryptStream unwound), so
// no background copy outlives the call. The plaintext is removed on every
// failure path.
func decryptToFile(ctx context.Context, identity, ciphertextPath, plainPath string) error {
	src, err := os.Open(ciphertextPath)
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(plainPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_TRUNC, 0o600)
	if err != nil {
		src.Close()
		return err
	}
	// Watchdog: closing the fds interrupts a blocked/ongoing DecryptStream.
	// The deferred close(watchDone) guarantees the watchdog exits — and the
	// function returns only after DecryptStream returned — so nothing
	// decrypts in the background after cancellation.
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		select {
		case <-ctx.Done():
			src.Close()
			dst.Close()
		case <-watchDone:
		}
	}()
	decErr := agekey.DecryptStream(identity, src, dst)
	// Normal-path close (the watchdog only fires on cancellation; a double
	// Close is harmless).
	if cerr := dst.Close(); cerr != nil && decErr == nil {
		decErr = cerr
	}
	src.Close()
	if decErr != nil {
		_ = os.Remove(plainPath) // best-effort plaintext wipe when the workdir is KEPT for diagnosis: a failed remove leaves the file but never masks the verification verdict (errcheck tolerated)
		if ctx.Err() != nil {
			return fmt.Errorf("decryption canceled: %w", ctx.Err())
		}
		return decErr
	}
	return ctx.Err() // non-nil only if cancellation raced the finish
}

// minimalEnv builds the subprocess environment from an explicit whitelist
// (ADR-004): the application's environment — credentials, PG* libpq
// settings, proxy vars — is NEVER inherited. HOME points into the workdir
// (writable, throwaway); PATH is kept only so PG utilities can locate
// helpers (no secret material).
func minimalEnv(home string) []string {
	env := []string{
		"HOME=" + home,
		"LC_ALL=C",
		"LANG=C",
		"TZ=UTC",
	}
	if p := os.Getenv("PATH"); p != "" {
		env = append(env, "PATH="+p)
	}
	return env
}

// checkExternalDiskBudget checks local free space when restoring to an external
// PostgreSQL server: only the decrypted plaintext dump lives on local disk
// (plus a 128 MiB margin).
func checkExternalDiskBudget(baseDir, ciphertextPath string) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(baseDir, &st); err != nil {
		return err
	}
	if st.Bsize <= 0 {
		return fmt.Errorf("statfs reported non-positive block size %d", st.Bsize)
	}
	free := st.Bavail * uint64(st.Bsize)
	info, err := os.Stat(ciphertextPath)
	if err != nil {
		return err
	}
	size := info.Size()
	if size < 0 {
		return fmt.Errorf("artifact size %d is negative", size)
	}
	need := uint64(size) + 128<<20
	if free < need {
		return fmt.Errorf("insufficient free space for external verification plaintext: %d bytes available, need ~%d", free, need)
	}
	return nil
}

const userTablesSQL = `SELECT count(*) FROM pg_tables WHERE schemaname NOT IN (` + pgclient.ExcludedInternalSchemasSQL + `)`

// countTables returns the number of user tables in the restored database.
func (v *Verifier) countTables(ctx context.Context, env []string, sockDir string) (int64, error) {
	out, err := v.runOutput(ctx, env, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres", "-X", "-At", "-v", "ON_ERROR_STOP=1",
		"-c", userTablesSQL)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("table count not numeric: %q", out)
	}
	return n, nil
}

// missingExtensions returns manifest extensions absent from
// pg_available_extensions (pre-restore feasibility).
func (v *Verifier) missingExtensions(ctx context.Context, env []string, sockDir string, expected []string) ([]string, error) {
	out, err := v.runOutput(ctx, env, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres", "-X", "-At", "-v", "ON_ERROR_STOP=1",
		"-c", `SELECT name FROM pg_available_extensions`)
	if err != nil {
		return nil, err
	}
	available := make(map[string]bool)
	for name := range strings.SplitSeq(out, "\n") {
		available[strings.TrimSpace(name)] = true
	}
	var missing []string
	for _, e := range expected {
		if !available[e] {
			missing = append(missing, e)
		}
	}
	return missing, nil
}

// missingInstalledExtensions returns manifest extensions absent from
// pg_extension after the restore (post-restore object-set proof).
func (v *Verifier) missingInstalledExtensions(ctx context.Context, env []string, sockDir string, expected []string) ([]string, error) {
	out, err := v.runOutput(ctx, env, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres", "-X", "-At", "-v", "ON_ERROR_STOP=1",
		"-c", `SELECT extname FROM pg_extension`)
	if err != nil {
		return nil, err
	}
	installed := make(map[string]bool)
	for name := range strings.SplitSeq(out, "\n") {
		installed[strings.TrimSpace(name)] = true
	}
	var missing []string
	for _, e := range expected {
		if !installed[e] {
			missing = append(missing, e)
		}
	}
	return missing, nil
}

func (v *Verifier) serverVersion(ctx context.Context, env []string, sockDir string) string {
	out, err := v.runOutput(ctx, env, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres", "-X", "-At", "-c",
		`SELECT version()`)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// boundedBuffer collects at most max bytes and records truncation, so a
// chatty subprocess can never balloon memory before an error is formatted
// (phase-5 review P1-06).
type boundedBuffer struct {
	buf       []byte
	max       int
	truncated bool
}

func newBoundedBuffer(max int) *boundedBuffer { return &boundedBuffer{max: max} }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(b.buf) < b.max {
		room := b.max - len(b.buf)
		if len(p) <= room {
			b.buf = append(b.buf, p...)
		} else {
			b.buf = append(b.buf, p[:room]...)
			b.truncated = true
		}
	} else {
		b.truncated = true
	}
	return len(p), nil // always report full consumption
}

func (b *boundedBuffer) String() string {
	s := string(b.buf)
	if b.truncated {
		s += "…[truncated]"
	}
	return s
}

const maxStructuredOutputBytes = 16 << 20

var errOutputTruncated = errors.New("command stdout exceeded maximum buffer limit")

// runOutput executes a command with the whitelisted environment and returns
// its trimmed, bounded STDOUT ONLY (separating stderr so psql NOTICE/WARNING
// lines can never pollute table counts, catalog rows, or SQL assertion outputs;
// Pi Review P1-4). On non-zero exit, stderr (or stdout fallback) is included in
// the returned error.
func (v *Verifier) runOutput(ctx context.Context, env []string, name string, args ...string) (string, error) {
	out, _, err := v.runOutputCap(ctx, env, 256*1024, false, name, args...)
	return out, err
}

// runOutputStrict executes a command with a larger explicit stdout cap and
// returns errOutputTruncated if output exceeds maxBytes (Codex P1-1, P2-2).
func (v *Verifier) runOutputStrict(ctx context.Context, env []string, maxBytes int, name string, args ...string) (string, error) {
	out, _, err := v.runOutputCap(ctx, env, maxBytes, true, name, args...)
	return out, err
}

func (v *Verifier) runOutputCap(ctx context.Context, env []string, maxBytes int, failOnTruncate bool, name string, args ...string) (string, bool, error) {
	full := filepath.Join(v.pgBin, name)
	cmd := exec.CommandContext(ctx, full, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	outBuf := newBoundedBuffer(maxBytes)
	errBuf := newBoundedBuffer(64 * 1024)
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(errBuf.String())
		if detail == "" {
			detail = strings.TrimSpace(outBuf.String())
		}
		return "", outBuf.truncated, fmt.Errorf("%s: %w: %s", name, err, detail)
	}
	if failOnTruncate && outBuf.truncated {
		return "", true, fmt.Errorf("%s: %w (%d bytes)", name, errOutputTruncated, maxBytes)
	}
	return strings.TrimSpace(outBuf.String()), outBuf.truncated, nil
}

// run executes a command and returns an error on non-zero exit.
func (v *Verifier) run(ctx context.Context, env []string, name string, args ...string) error {
	_, err := v.runOutput(ctx, env, name, args...)
	return err
}
