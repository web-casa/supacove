// Command supacove is the single-binary entrypoint for the self-hosted
// backup control plane. Subcommands:
//
//	serve                     run the web server (default)
//	bootstrap                 print a one-time admin bootstrap token
//	reset-password <username> reset a local password and revoke its sessions
//	version                   print build information
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"crypto/sha256"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/auth"
	"github.com/web-casa/supacove/backend/internal/config"
	"github.com/web-casa/supacove/backend/internal/db"
	"github.com/web-casa/supacove/backend/internal/jobs"
	"github.com/web-casa/supacove/backend/internal/limiter"
	"github.com/web-casa/supacove/backend/internal/outbox"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	"github.com/web-casa/supacove/backend/internal/scheduler"
	"github.com/web-casa/supacove/backend/internal/server"
	"github.com/web-casa/supacove/backend/internal/staging"
	"github.com/web-casa/supacove/backend/internal/stats"
	"github.com/web-casa/supacove/backend/internal/verifier"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	// Strip inherited PG* variables FIRST: both pgx and libpq honor them, and
	// a hostile/foreign environment (PGOPTIONS, PGSERVICE, PGSSLROOTCERT…)
	// must never alter backup semantics (round-1 review P1-08).
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "PG") {
			_ = os.Unsetenv(name)
		}
	}

	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = runServe()
	case "bootstrap":
		err = runBootstrap()
	case "reset-password":
		if len(os.Args) < 3 {
			err = errors.New("usage: supacove reset-password <username>")
			break
		}
		err = runResetPassword(os.Args[2])
	case "healthcheck":
		err = runHealthcheck()
	case "age":
		if len(os.Args) < 3 {
			err = errors.New("usage: supacove age [init [--classic]|show|verify --identity-file <path>]")
			break
		}
		err = runAge(os.Args[2], os.Args[3:])
	case "version":
		fmt.Printf("supacove %s (commit %s, built %s)\n", version, commit, buildDate)
	case "help", "-h", "--help":
		fmt.Print("usage: supacove [serve|bootstrap|reset-password <username>|age <init|show|verify>|healthcheck|version]\n")
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newLogger() *slog.Logger {
	level := slog.LevelInfo
	switch os.Getenv("SB_LOG_LEVEL") {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

func mustLoadConfig(log *slog.Logger) *config.Config {
	cfg, err := config.Load()
	if err != nil {
		fatal(log, err)
	}
	return cfg
}

func openStore(cfg *config.Config, log *slog.Logger) *db.Store {
	store, err := db.Open(cfg.DataDir)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrLocked):
			log.Error("another supacove instance holds the advisory lock on this data directory",
				"data_dir", cfg.DataDir)
		case errors.Is(err, db.ErrLegacyInstance):
			log.Error("a legacy supabackup instance is still running on this data directory; "+
				"stop it (and any legacy CLI commands), then start supacove again — "+
				"the data files migrate automatically on the first start",
				"data_dir", cfg.DataDir)
		case errors.Is(err, db.ErrInconsistentState):
			log.Error("data directory mixes supabackup and supacove files in a way supacove will not auto-resolve; "+
				"stop ALL processes (server and CLI, both generations) and follow the error's guidance",
				"err", err, "data_dir", cfg.DataDir)
		default:
			fatal(log, err)
		}
		os.Exit(1)
	}
	return store
}

// openStoreCLIWithSchema opens the store for a CLI utility command. If the
// exclusive lock is free (server not running), it migrates the schema under
// the lock; otherwise it attaches lockless and only verifies the schema is
// already migrated — CLI commands never migrate beside a running server
// (review P1-06).
func openStoreCLIWithSchema(cfg *config.Config, log *slog.Logger) (*db.Store, error) {
	store, err := db.Open(cfg.DataDir)
	if err == nil {
		// We hold the lock: safe to migrate.
		if err := store.Migrate(context.Background()); err != nil {
			store.Close()
			return nil, err
		}
		if err := store.CheckSchemaCompatibility(context.Background()); err != nil {
			store.Close()
			return nil, err
		}
		return store, nil
	}
	if !errors.Is(err, db.ErrLocked) {
		return nil, err
	}
	store, err = db.OpenForCLI(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	if err := store.EnsureFreshSchemaForCLI(context.Background()); err != nil {
		store.Close()
		return nil, fmt.Errorf("cannot run beside an initializing server: %w", err)
	}
	return store, nil
}

func fatal(log *slog.Logger, err error) {
	log.Error("fatal", "err", err)
	os.Exit(1)
}

// detectPGBin finds a complete PostgreSQL SERVER installation
// (initdb/pg_ctl/postgres/pg_restore/psql), most recent numeric major first,
// across the standard Debian/PGDG /usr/lib/postgresql/<major>/bin locations.
func detectPGBin() (string, error) {
	entries, err := os.ReadDir("/usr/lib/postgresql")
	if err != nil {
		return "", fmt.Errorf("read /usr/lib/postgresql: %w", err)
	}
	type candidate struct {
		major int
		dir   string
	}
	var cands []candidate
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		maj, err := strconv.Atoi(e.Name())
		if err != nil || maj < 14 {
			continue
		}
		dir := filepath.Join("/usr/lib/postgresql", e.Name(), "bin")
		complete := true
		for _, bin := range []string{"initdb", "pg_ctl", "postgres", "pg_restore", "psql"} {
			st, serr := os.Stat(filepath.Join(dir, bin))
			if serr != nil || st.IsDir() {
				complete = false
				break
			}
		}
		if complete {
			cands = append(cands, candidate{major: maj, dir: dir})
		}
	}
	if len(cands) == 0 {
		return "", errors.New("no complete PostgreSQL server installation found under /usr/lib/postgresql/*/bin")
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].major > cands[j].major })
	return cands[0].dir, nil
}

func runServe() error {
	log := newLogger()
	cfg := mustLoadConfig(log)
	if err := pgclient.SetRootCAFile(cfg.PGRootCAFile); err != nil {
		return fmt.Errorf("load SB_PG_SSLROOTCERT: %w", err)
	}
	if cfg.PGRootCAFile != "" {
		log.Info("custom PostgreSQL root CA configured", "file", cfg.PGRootCAFile)
	}

	// Lock first, then create the secret: two concurrent first starts would
	// otherwise race to write different keys (review P1-04).
	store := openStore(cfg, log)
	defer store.Close()

	// Protocol B: the application master secret encrypts stored credentials
	// (used from Phase 2). Losing it never affects backup-file recoverability.
	key, err := config.LoadOrCreateSecret(cfg.SecretFile)
	if err != nil {
		return fmt.Errorf("load master secret: %w", err)
	}
	fingerprint := sha256.Sum256(key)
	log.Info("master secret loaded", "fingerprint", fmt.Sprintf("%x", fingerprint[:6]))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := store.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// Refuse to serve on top of a database written by a NEWER binary.
	if err := store.CheckSchemaCompatibility(ctx); err != nil {
		return err
	}
	instanceID, err := jobs.EnsureInstanceID(store.DB)
	if err != nil {
		return fmt.Errorf("ensure instance id: %w", err)
	}

	authStore := auth.NewStore(store.DB)
	srv := server.New(store, authStore, cfg, key, limiter.New(), log, server.BuildInfo{
		Version: version, Commit: commit, BuildDate: buildDate,
	})

	// Backup kernel (Phase 2): staging orphans → interrupted recovery → worker.
	stg := staging.New(cfg.DataDir)
	if err := stg.Ensure(); err != nil {
		return fmt.Errorf("prepare staging: %w", err)
	}
	if removed, err := stg.OrphanCleanupStartup(); err != nil {
		// A credential dir that cannot be removed is a security finding.
		log.Error("staging orphan cleanup incomplete", "removed", removed, "err", err)
	} else if len(removed) > 0 {
		log.Info("staging orphans removed", "count", len(removed))
	}
	runner := jobs.NewRunner(store, key, stg.Dir,
		func(ctx context.Context) (string, error) { return srv.RecipientFor(ctx) }, log)
	runner.SetQuota(cfg.StagingQuotaBytes)
	runner.SetLocalKeep(cfg.LocalKeep)
	runner.SetJobTimeout(cfg.JobTimeout)
	runner.SetFailedArtifactTTL(time.Duration(cfg.FailedArtifactTTLHours) * time.Hour)
	runner.SetDumpOptions(cfg.DumpCompress, cfg.DumpStatistics)
	runner.SetStatsRecorder(stats.New(store.DB))
	// Encrypt any legacy plaintext webhook/heartbeat URLs in place. Failure
	// does not block startup (legacy plaintext remains readable via
	// DecryptSecretString), but is surfaced loudly so operators can resolve it.
	if migrated, merr := jobs.EncryptLegacyURLs(ctx, store.DB, key); merr != nil {
		log.Error("legacy webhook/heartbeat URL encryption migration failed", "err", merr)
	} else if migrated > 0 {
		log.Info("encrypted legacy webhook/heartbeat URLs at rest", "count", migrated)
	}

	// SB_HEARTBEAT_URL is the FALLBACK heartbeat for databases without
	// their own config (Phase 7: per-database dead-man switches take
	// precedence; set via PUT /api/databases/{id}/schedule).
	if hb := strings.TrimSpace(os.Getenv("SB_HEARTBEAT_URL")); hb != "" {
		if err := server.ValidateWebhookURL(hb); err != nil {
			return fmt.Errorf("invalid SB_HEARTBEAT_URL: %w", err)
		}
		runner.SetHeartbeatURL(hb)
		log.Info("fallback heartbeat configured", "enabled", true) // URL content stays out of logs (round-4 P1-04 remainder)
	}
	// Restore verification (ADR-004): OFF unless the administrator
	// explicitly enabled it AND provided the age identity — a deliberate
	// trust decision, since verification restores dumps in a same-UID
	// throwaway PostgreSQL instance (NOT a sandbox) and decrypts artifacts.
	// Both states are logged distinctly so the effective mode is always
	// observable at startup (phase-5 review P1-04).
	if cfg.VerifyEnabled {
		identityRaw, rerr := os.ReadFile(cfg.VerifyIdentityFile)
		if rerr != nil {
			return fmt.Errorf("read SB_VERIFY_IDENTITY_FILE: %w", rerr)
		}
		pgBin := cfg.VerifyPGBin
		if pgBin == "" {
			var derr error
			pgBin, derr = detectPGBin()
			if derr != nil {
				return fmt.Errorf("SB_VERIFY_ENABLED is set but no PostgreSQL server installation was found (%w); install postgresql-19 or set SB_VERIFY_PGBIN", derr)
			}
		}
		ver, verr := verifier.New(verifier.Config{PGBin: pgBin, BaseDir: filepath.Join(cfg.DataDir, "verify")})
		if verr != nil {
			// The admin explicitly asked for verification; a broken setup is
			// a startup failure, never a silent skip.
			return fmt.Errorf("restore verification enabled but unavailable: %w", verr)
		}
		if cerr := ver.CleanupResidual(); cerr != nil {
			// A failed residual cleanup may leave a live throwaway PG or
			// unrecoverable state behind; starting ANOTHER instance on top
			// would violate the one-instance budget. Disable verification
			// loudly instead of proceeding half-cleaned (round-3 review).
			log.Error("verification residual cleanup FAILED — restore verification stays DISABLED for this run; resolve the verify workdir manually",
				"err", cerr)
		} else {
			runner.SetVerifier(ver)
			runner.SetVerifyIdentity(strings.TrimSpace(string(identityRaw)))
			runner.SetVerifyTimeout(cfg.VerifyTimeout)
			runner.SetExternalVerifierDefaults(cfg.VerifyMode, cfg.VerifyTargetURI, instanceID)
			sweepCtx, sweepCancel := context.WithTimeout(ctx, 15*time.Second)
			runner.SweepExternalResiduals(sweepCtx)
			sweepCancel()
			log.Info("restore verification ENABLED (ADR-004: same-UID embedded PostgreSQL / optional external target; NOT a sandbox)",
				"pg_bin", pgBin, "timeout", cfg.VerifyTimeout.String(), "mode", cfg.VerifyMode,
				"has_env_external_target", cfg.VerifyTargetURI != "", "instance_id", instanceID)
		}
	} else {
		log.Info("restore verification disabled (set SB_VERIFY_ENABLED=1 with SB_VERIFY_IDENTITY_FILE to enable; see ADR-004)")
	}
	srv.SetRunner(runner, stg.Dir)
	if n, err := runner.RecoverInterrupted(ctx); err != nil {
		return fmt.Errorf("recover interrupted jobs: %w", err)
	} else if n > 0 {
		log.Warn("jobs interrupted by previous shutdown", "count", n)
	}
	// Protocol C restart convergence: complete interrupted remote commits
	// BEFORE the worker claims new jobs. Then regenerate recovery kits that
	// a historical write failure left behind, and re-queue verifications
	// that were pending at shutdown (phase-5 review P1-09/P1-06).
	runner.ResumeRemotePhase(ctx)
	// AFTER the resume attempt: shutdown-interrupted artifacts still
	// eligible for a future resume keep their grace window; only those past
	// the TTL — and never-resumed failed/canceled ones — are reclaimed
	// (overall review P1-K1).
	runner.PruneExpiredArtifacts(ctx)
	runner.BackfillRecoveryKits(ctx)
	runner.Start(ctx)
	defer runner.Stop()

	// Phase 4: cron scheduler for automatic backups. Webhooks are read from
	// the DB by the notifier at delivery time — no preloading needed.
	sched := scheduler.New(store.DB, runner, log, 30*time.Second)
	sched.Start(ctx)
	defer sched.Stop()

	// Phase 7: transactional notification outbox with bounded retries.
	notifier := outbox.New(store.DB, log, 10*time.Second)
	notifier.SetEncryptionKey(key)
	notifier.Start(ctx)
	defer notifier.Stop()
	if pending, _, nerr := outbox.Counts(ctx, store.DB); nerr == nil && pending > 0 {
		log.Info("notification outbox state", "pending", pending)
	}

	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Router(),
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout & WriteTimeout bound ordinary control-plane JSON calls;
		// streaming downloads and slow operational sync endpoints clear the
		// per-request write deadline via Server.longDeadlineForSlowPaths.
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   30 * time.Second,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	// Hourly purge of expired sessions and bootstrap tokens; uses its own
	// cancellable child context so a ListenAndServe startup error cancels it
	// BEFORE bgWG.Wait() (avoiding a LIFO-defer deadlock with signal stop()).
	purgeCtx, cancelPurge := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	bgWG.Add(1)
	defer func() {
		cancelPurge()
		bgWG.Wait()
	}()
	go func() {
		defer bgWG.Done()
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-purgeCtx.Done():
				return
			case <-t.C:
				callCtx, cancel := context.WithTimeout(purgeCtx, 10*time.Second)
				if err := authStore.PurgeExpired(callCtx); err != nil && purgeCtx.Err() == nil {
					log.Error("purge expired", "err", err)
				}
				cancel()
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr, "data_dir", cfg.DataDir)
		errCh <- httpSrv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Error("graceful shutdown", "err", err)
		}
		return nil
	}
}

func runBootstrap() error {
	log := newLogger()
	cfg := mustLoadConfig(log)
	store, err := openStoreCLIWithSchema(cfg, log)
	if err != nil {
		return err
	}
	defer store.Close()

	ctx := context.Background()
	authStore := auth.NewStore(store.DB)
	if has, err := authStore.HasUser(ctx); err != nil {
		return err
	} else if has {
		return errors.New("already initialized: use `supacove reset-password <username>` instead")
	}
	token, err := authStore.CreateBootstrapToken(cfg.BootstrapTokenTTL)
	if err != nil {
		return err
	}
	fmt.Printf("One-time bootstrap token (valid %s):\n\n  %s\n\nUse it in the web UI to create the admin account. It will not be shown again.\n",
		cfg.BootstrapTokenTTL, token)
	return nil
}

func runResetPassword(username string) error {
	log := newLogger()
	cfg := mustLoadConfig(log)
	store, err := openStoreCLIWithSchema(cfg, log)
	if err != nil {
		return err
	}
	defer store.Close()

	ctx := context.Background()
	newPass, err := auth.NewStore(store.DB).ResetPassword(ctx, username)
	if err != nil {
		return err
	}
	fmt.Printf("New password for %s (all existing sessions were revoked):\n\n  %s\n\nStore it in your password manager; it will not be shown again.\n",
		username, newPass)
	return nil
}

// runAge implements the protocol-B key lifecycle:
//   - init: generate a keypair, store ONLY the recipient, print the private
//     key exactly once with explicit loss warnings;
//   - show: print the stored recipient and its fingerprint;
//   - verify: round-trip a canary through encrypt(recipient)/decrypt(identity)
//     to prove the offline identity matches before the first real backup.
func runAge(action string, args []string) error {
	log := newLogger()
	cfg := mustLoadConfig(log)

	switch action {
	case "init":
		classic := false
		for _, arg := range args {
			switch arg {
			case "--classic":
				classic = true
			default:
				return fmt.Errorf("unknown flag %q (usage: supacove age init [--classic])", arg)
			}
		}
		store, err := openStoreCLIWithSchema(cfg, log)
		if err != nil {
			return err
		}
		defer store.Close()
		var existing string
		if err := store.DB.QueryRow(`SELECT value FROM settings WHERE key = 'age_recipient'`).Scan(&existing); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check existing age recipient: %w", err)
		}
		if existing != "" {
			return fmt.Errorf("age recipient already configured (key id %s); rotating requires a deliberate decision", agekey.Fingerprint(existing))
		}
		var identity, recipient string
		if classic {
			identity, recipient, err = agekey.GenerateClassic()
		} else {
			identity, recipient, err = agekey.Generate()
		}
		if err != nil {
			return err
		}
		algNote := "ML-KEM-768 + X25519 (post-quantum hybrid; offline restore requires age >= 1.3.0)"
		if classic {
			algNote = "X25519 (classic; offline restore works with age >= 1.0)"
		}
		// Keep fail-safe ordering: deliver the private key to stdout BEFORE
		// committing the recipient so a broken pipe never configures a key
		// whose private half the operator never received.
		if _, err := fmt.Fprintf(os.Stdout, "# generated by supacove (%s) — save OFFLINE; losing it makes backups unreadable\n%s\n", algNote, identity); err != nil {
			return fmt.Errorf("could not write the identity to stdout; NOTHING has been configured, retry: %w", err)
		}
		if _, err := fmt.Fprintf(os.Stderr, `age keypair generated.

Algorithm: %s

The file you just captured (stdout) is the ONLY way to decrypt every
backup created from now on. Save it offline NOW. It is NOT stored by
supacove and will never be shown again. Verify it with:

  supacove age verify --identity-file <file>

Recipient (public, stored in supacove): %s
Key ID: %s
`, algNote, recipient, agekey.Fingerprint(recipient)); err != nil {
			fmt.Fprintln(os.Stderr, "(stderr write failed)")
		}
		tx, err := store.DB.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var raced string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key = 'age_recipient'`).Scan(&raced); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if raced != "" {
			return fmt.Errorf("age recipient was configured concurrently (key id %s); discard the identity just printed", agekey.Fingerprint(raced))
		}
		if _, err := tx.Exec(
			`INSERT INTO settings (key, value) VALUES ('age_recipient', ?), ('age_key_id', ?)`,
			recipient, agekey.Fingerprint(recipient)); err != nil {
			return err
		}
		return tx.Commit()

	case "show":
		store, err := db.OpenForCLI(cfg.DataDir)
		if err != nil {
			return err
		}
		defer store.Close()
		var recipient, keyID string
		err = store.DB.QueryRow(`SELECT value FROM settings WHERE key = 'age_recipient'`).Scan(&recipient)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("age is not configured yet; run `supacove age init`")
		}
		if err != nil {
			return err
		}
		_ = store.DB.QueryRow(`SELECT value FROM settings WHERE key = 'age_key_id'`).Scan(&keyID)
		algDesc := agekey.Algorithm(recipient)
		switch algDesc {
		case agekey.AlgorithmHybrid:
			algDesc = "mlkem768x25519 (post-quantum hybrid; requires age >= 1.3.0)"
		case agekey.AlgorithmClassic:
			algDesc = "x25519 (classic)"
		}
		fmt.Printf("recipient: %s\nkey id:    %s\nalgorithm: %s\n", recipient, keyID, algDesc)
		return nil

	case "verify":
		var identityFile string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--identity-file" {
				identityFile = args[i+1]
			}
		}
		if identityFile == "" {
			return errors.New("usage: supacove age verify --identity-file <path>")
		}
		raw, err := os.ReadFile(identityFile)
		if err != nil {
			return err
		}
		store, err := db.OpenForCLI(cfg.DataDir)
		if err != nil {
			return err
		}
		defer store.Close()
		var recipient string
		if err := store.DB.QueryRow(`SELECT value FROM settings WHERE key = 'age_recipient'`).Scan(&recipient); err != nil {
			return errors.New("age is not configured yet; run `supacove age init`")
		}
		canary := fmt.Sprintf("supacove canary %d", time.Now().UnixNano())
		var enc strings.Builder
		if err := agekey.EncryptStream(recipient, strings.NewReader(canary), &enc); err != nil {
			return fmt.Errorf("encrypt canary: %w", err)
		}
		var dec strings.Builder
		if err := agekey.DecryptStream(string(raw), strings.NewReader(enc.String()), &dec); err != nil {
			return fmt.Errorf("DECRYPT FAILED — this identity does not match the stored recipient: %w", err)
		}
		if dec.String() != canary {
			return errors.New("round-trip mismatch after decryption")
		}
		fmt.Printf("OK: identity matches recipient %s (key id %s)\n", recipient, agekey.Fingerprint(recipient))
		return nil

	default:
		return fmt.Errorf("unknown age action %q", action)
	}
}

// runHealthcheck is used by the container HEALTHCHECK: probe this instance's
// liveness endpoint with a short timeout. Exit 0 = alive.
func runHealthcheck() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return fmt.Errorf("invalid SB_ADDR %q: %w", cfg.Addr, err)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	url := fmt.Sprintf("http://%s/api/healthz", net.JoinHostPort(host, port))
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("liveness probe %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("liveness probe %s: status %d", url, resp.StatusCode)
	}
	return nil
}
