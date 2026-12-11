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
	Duration      time.Duration
	ErrorMessage  string
	ServerVersion string // version() of the embedded instance (profile evidence)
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

	// 0) Fast pre-initdb major-version & PG 19 compatibility check (Pi P2-3 & P0-1):
	// avoid burning disk/CPU on decryption and initdb when the embedded binary
	// cannot verify this archive.
	reqMajor := max(input.SourceMajor, input.MinRestoreMajor)
	binMajor := v.binaryMajor(ctx, minimalEnv(v.baseDir))
	if binMajor > 0 {
		if reqMajor > 0 && reqMajor > binMajor {
			return fail(StatusUnsupported,
				"embedded PG %d cannot verify archive requiring PostgreSQL >= %d", binMajor, reqMajor)
		}
		if binMajor >= 19 && strings.EqualFold(strings.TrimSpace(input.StandardConformingStrings), "off") &&
			input.ClientMajor > 0 && input.ClientMajor < 19 {
			return fail(StatusUnsupported,
				"embedded PG %d permanently enforces standard_conforming_strings=on and cannot safely verify an archive dumped by pg_dump %d from a server with standard_conforming_strings=off; re-dump with pg_dump >= 19 or set standard_conforming_strings=on",
				binMajor, input.ClientMajor)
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
	sockDirPrepared := false
	fallbackSockDir := ""
	// Unix-domain sockets are capped at 107 bytes INCLUDING the socket name
	// postgres creates (.s.PGSQL.5432) — a deeply nested base directory
	// would make every verification fail at startup. Fall back to a short
	// temp-dir socket location when the natural path cannot fit.
	if len(sockDir)+len("/.s.PGSQL.5432") > 100 {
		fallback, ferr := os.MkdirTemp("", "sbv-sock-")
		if ferr != nil {
			os.RemoveAll(workDir)
			return fail(StatusFailed, "socket path %s exceeds the 107-byte unix-socket limit and the short-path fallback failed: %v", sockDir, ferr)
		}
		sockDir = fallback
		fallbackSockDir = fallback
		sockDirPrepared = true
	}
	plainPath := filepath.Join(workDir, "plaintext.dump")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		if fallbackSockDir != "" {
			_ = os.RemoveAll(fallbackSockDir)
		}
		os.RemoveAll(workDir) // partial creation must not leak the first dir (P1-06)
		return fail(StatusFailed, "create %s: %v", dataDir, err)
	}
	if !sockDirPrepared {
		if err := os.Mkdir(sockDir, 0o700); err != nil {
			os.RemoveAll(workDir)
			return fail(StatusFailed, "create %s: %v", sockDir, err)
		}
	}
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
		_ = os.Remove(plainPath)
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
	// 2) Disk budget (phase-5 review P1-06): the restore peak needs the
	// plaintext dump AND a PG data directory of roughly that size. Refuse —
	// before touching anything — when free space cannot cover 2× the
	// ciphertext plus a floor margin.
	if err := checkDiskBudget(v.baseDir, input.CiphertextPath); err != nil {
		return fail(StatusFailed, "disk budget: %v", err)
	}

	// 3) Decrypt into the restricted temp file (0600 by umask-enforced mode).
	if err := decryptToFile(ctx, input.Identity, input.CiphertextPath, plainPath); err != nil {
		return fail(StatusFailed, "age decrypt: %v", err)
	}

	pgOpts := fmt.Sprintf(
		"-c listen_addresses= -c unix_socket_directories='%s' -c fsync=off -c synchronous_commit=off",
		strings.ReplaceAll(sockDir, "'", "''"))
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
			return fail(StatusUnsupported,
				"embedded PG instance cannot provide required extensions: %s", strings.Join(missing, ", "))
		}
	}

	// 6b) Pre-create non-system dependency roles (NOLOGIN NOSUPERUSER) so
	// ACL grants on objects succeed cleanly inside the throwaway cluster (Pi P1-2).
	if len(input.Roles) > 0 {
		if err := v.precreateRoles(ctx, env, sockDir, input.Roles); err != nil {
			return fail(StatusFailed, "pre-create roles: %v", err)
		}
	}

	// 7) pg_restore --exit-on-error (with Supabase profile TOC filtering when applicable).
	restoreArgs := []string{"--dbname=" + connStr, "--exit-on-error", "--no-owner"}
	if input.Platform == "supabase" {
		tocPath, terr := v.filteredSupabaseTOC(ctx, env, workDir, plainPath)
		if terr != nil {
			return fail(StatusFailed, "supabase TOC filter: %v", terr)
		}
		if tocPath != "" {
			restoreArgs = append(restoreArgs, "--use-list="+tocPath)
		}
	}
	restoreArgs = append(restoreArgs, plainPath)
	if err := v.run(ctx, env, "pg_restore", restoreArgs...); err != nil {
		return fail(StatusFailed, "pg_restore: %v (target may be partially restored; instance is discarded)", err)
	}

	// 8) Expected-object-set check: restored user tables vs manifest count;
	// restored extensions vs manifest list. Zero-error restore alone does
	// NOT prove the object set survived (P1-08).
	tables, err := v.countTables(ctx, env, sockDir)
	if err != nil {
		return fail(StatusFailed, "consistency check: %v", err)
	}
	if input.ExpectedTables >= 0 && tables != input.ExpectedTables {
		return fail(StatusFailed,
			"object-set mismatch: manifest declares %d user tables, restore produced %d",
			input.ExpectedTables, tables)
	}
	if len(input.ExpectedExtensions) > 0 {
		missing, err := v.missingInstalledExtensions(ctx, env, sockDir, input.ExpectedExtensions)
		if err != nil {
			return fail(StatusFailed, "extension presence check: %v", err)
		}
		if len(missing) > 0 {
			return fail(StatusFailed, "extensions missing after restore: %s", strings.Join(missing, ", "))
		}
	}
	serverVersion := v.serverVersion(ctx, env, sockDir)

	// The deferred cleanup stops the instance; a failure there downgrades
	// the result and preserves the workdir (see the deferred func above).
	res = Result{
		Status:        StatusVerified,
		TablesFound:   tables,
		Duration:      time.Since(start),
		ServerVersion: serverVersion,
		Detail:        verifiedDetail(input, tables, serverVersion),
	}
	return res
}

// verifiedDetail states EXACTLY what was proven. The count check proves
// the TABLE COUNT, not the full object set — object names, views, routines
// and roles are NOT compared (no TOC capture yet), and the wording must not
// overclaim (round-3 P1-08). Legacy manifests without tableCount say so
// explicitly.
func verifiedDetail(input Input, tables int64, serverVersion string) string {
	scope := "pg_restore completed without SQL errors"
	if input.ExpectedTables >= 0 {
		scope = fmt.Sprintf("manifest-declared table count matched (%d user tables)", input.ExpectedTables)
		if len(input.ExpectedExtensions) > 0 {
			scope += fmt.Sprintf(" and %d declared extensions present", len(input.ExpectedExtensions))
		}
		scope += "; object NAMES beyond the table count were not compared (no TOC capture)"
	} else {
		scope += fmt.Sprintf("; %d user tables restored", tables)
		scope += "; table-count cross-check unavailable (manifest carries no tableCount — legacy manifest)"
	}
	if len(input.Roles) > 0 {
		scope += "; manifest dependency roles pre-created as NOLOGIN NOSUPERUSER"
	}
	return fmt.Sprintf("restored into embedded PostgreSQL (%s): %s", ProfileName(serverVersion), scope)
}

// joinDetail appends an annotation to a detail string.
func joinDetail(detail, annotation string) string {
	if detail == "" {
		return annotation
	}
	return detail + "; " + annotation
}

// checkDiskBudget refuses to start when free space on the verifier base
// directory cannot cover the restore peak: the plaintext dump (which can be
// much larger than the compressed ciphertext) plus a PG data directory of
// comparable size. Budget: 2× the ciphertext size + 256 MiB floor.
func checkDiskBudget(baseDir, ciphertextPath string) error {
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
		if strings.EqualFold(role, "postgres") || strings.EqualFold(role, "verifier") ||
			strings.EqualFold(role, "PUBLIC") || strings.HasPrefix(strings.ToLower(role), "pg_") {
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

func (v *Verifier) filteredSupabaseTOC(ctx context.Context, env []string, workDir, plainPath string) (string, error) {
	toc, err := v.runOutput(ctx, env, "pg_restore", "--list", plainPath)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for line := range strings.SplitSeq(toc, "\n") {
		if strings.Contains(line, " ACL graphql_public FUNCTION graphql(") ||
			strings.Contains(line, " ACL graphql_public FUNCTION get_schema_version(") {
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	tocPath := filepath.Join(workDir, "restore.toc")
	if err := os.WriteFile(tocPath, []byte(out.String()), 0o600); err != nil {
		return "", err
	}
	return tocPath, nil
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

const userTablesSQL = `SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema','pg_toast')`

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

// runOutput executes a command with the whitelisted environment and returns
// its trimmed, bounded combined stdout/stderr. Commands run in their own
// process group with a bounded WaitDelay so grandchildren cannot hold pipes
// open indefinitely on timeout/cancellation.
func (v *Verifier) runOutput(ctx context.Context, env []string, name string, args ...string) (string, error) {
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
	bb := newBoundedBuffer(64 * 1024)
	cmd.Stdout = bb
	cmd.Stderr = bb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, bb.String())
	}
	return strings.TrimSpace(bb.String()), nil
}

// run executes a command and returns an error on non-zero exit.
func (v *Verifier) run(ctx context.Context, env []string, name string, args ...string) error {
	_, err := v.runOutput(ctx, env, name, args...)
	return err
}
