// Package jobs — restore verification pipeline (phase-5 review P1-04/05/06,
// P2-02). ONE worker goroutine owns every verification run, fed by a
// bounded queue, bound to the Runner lifecycle: Stop cancels the in-flight
// run and joins the worker before returning. The queue entry holds the
// artifact lease from ENQUEUE time (not just execution), so retention and
// local pruning can never delete a verification input — queued or running —
// and the lease check is a single map operation under the runner mutex
// (round-2 P1-09: check-then-start TOCTOU closed by construction).
package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/manifest"
	"github.com/web-casa/supacove/backend/internal/outbox"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	redactpkg "github.com/web-casa/supacove/backend/internal/redact"
	"github.com/web-casa/supacove/backend/internal/verifier"
)

// VerifyEngine is the runner-facing verification capability. An interface
// so tests can inject a fake engine with real lifecycle semantics.
type VerifyEngine interface {
	Verify(ctx context.Context, input verifier.Input) verifier.Result
}

// verifyQueueCap bounds the pending-verification queue. Backup concurrency
// is 1, so this only buffers bursts across successive backups; overflow
// degrades to an honest 'skipped' state, never an unbounded backlog.
const verifyQueueCap = 4

// Default wall-time budget for one verification run.
const defaultVerifyTimeout = 5 * time.Minute

// verifyRequest is one queued verification: the job to verify plus the
// secret redactor captured from the originating run (phase-5 review P2-02:
// async error details pass the same redaction chain as synchronous ones).
type verifyRequest struct {
	jobID  int64
	redact func(string) string
}

// SetVerifier wires the embedded restore verification engine (nil disables).
func (r *Runner) SetVerifier(v VerifyEngine) { r.verifier = v }

// SetVerifyIdentity provides the age identity used to decrypt artifacts for
// verification. Empty (default) means verification cannot decrypt and is
// recorded as skipped with that reason — never a silent no-op.
func (r *Runner) SetVerifyIdentity(identity string) { r.verifyIdentity = identity }

// SetHeartbeatURL configures the FALLBACK dead-man switch URL for databases
// without their own heartbeat config (Phase 7: per-database config wins).
// Must be called before Start. Empty string disables the fallback.
func (r *Runner) SetHeartbeatURL(url string) { r.heartbeatURL = url }

// SetVerifyTimeout overrides the per-run verification budget (configured via
// SB_VERIFY_TIMEOUT or test hooks).
func (r *Runner) SetVerifyTimeout(d time.Duration) {
	if d > 0 {
		r.verifyTimeout = d
	}
}

// SetExternalVerifierDefaults configures instance-wide external verification
// fallback defaults (SB_VERIFY_MODE, SB_VERIFY_TARGET_URI[_FILE], and the
// persistent 8-hex instance_id used to scope external temp DBs).
func (r *Runner) SetExternalVerifierDefaults(mode, targetURI, instanceID string) {
	if m := strings.TrimSpace(mode); m != "" {
		r.defaultVerifyMode = m
	}
	r.defaultExternalURI = strings.TrimSpace(targetURI)
	r.instanceID = strings.TrimSpace(instanceID)
}

// SweepExternalResiduals runs best-effort startup cleanup of orphaned
// `sb_verify_<instanceID>_*` temporary databases and ephemeral roles across
// both the global env fallback target and every active verify_target in SQLite.
func (r *Runner) SweepExternalResiduals(ctx context.Context) {
	if len(r.instanceID) != 8 {
		return
	}
	sweepOne := func(label string, ci *pgclient.ConnInfo) {
		if ci == nil {
			return
		}
		n, err := verifier.SweepExternalResiduals(ctx, ci, r.instanceID, time.Hour)
		if err != nil {
			r.log.Warn("external verifier residual sweep warning", "target", label, "err", pgclient.SanitizeMessage(err.Error()))
		} else if n > 0 {
			r.log.Info("swept orphaned external verification databases", "target", label, "count", n)
		}
	}
	if r.defaultExternalURI != "" {
		if ci, err := pgclient.ParseURI(r.defaultExternalURI); err == nil {
			sweepOne("env-default", ci)
		}
	}
	targets, err := ListVerifyTargets(r.authDB, r.key)
	if err != nil {
		return
	}
	for _, vt := range targets {
		plain, derr := crypto.Decrypt(r.key, vt.ConnEncrypted)
		if derr != nil {
			continue
		}
		ci, perr := pgclient.ParseURI(string(plain))
		if perr != nil {
			continue
		}
		sweepOne(vt.Name, ci)
	}
}

// startVerifyWorker launches the single verification worker. Called from
// Start() after the runner lifetime context exists; the worker joins the
// runner WaitGroup so Stop waits for it (P1-06).
func (r *Runner) startVerifyWorker(lifeCtx context.Context) {
	r.wg.Go(func() {
		for {
			select {
			case <-lifeCtx.Done():
				return
			case req := <-r.verifyQueue:
				r.runVerification(lifeCtx, req)
			}
		}
	})
}

// initialVerifyState returns the verification state a freshly succeeded job
// starts with, given the verifier configuration. Shared by runJob and the
// restart success path so no observer can ever see a succeeded job without
// a verification state (P2-02).
func (r *Runner) initialVerifyState() (status, detail string) {
	if r.verifier == nil {
		return "skipped", "restore verification is not enabled on this instance (SB_VERIFY_ENABLED; see ADR-004)"
	}
	if r.verifyIdentity == "" {
		return "skipped", "verification enabled but no age identity provided to the instance (SB_VERIFY_IDENTITY_FILE); artifacts cannot be decrypted for automatic restore checks"
	}
	return "pending", ""
}

// acquireVerifyLease registers the artifact lease and marks the job
// 'pending'. Ownership rules (round-3 R3-P1-02/R3-P2-01): a job that is
// ALREADY leased is refused — duplicate enqueues never enter the queue, so
// an overflow release can never drop somebody else's lease; a failed state
// write rolls the lease back instead of leaking an ownerless block.
func (r *Runner) acquireVerifyLease(jobID int64) bool {
	r.mu.Lock()
	if r.verifyInFlight[jobID] {
		r.mu.Unlock()
		r.log.Warn("verification already queued/running for this job; ignoring duplicate enqueue", "job", jobID)
		return false
	}
	r.verifyInFlight[jobID] = true
	r.mu.Unlock()
	_, err := r.authDB.Exec(`
		UPDATE jobs SET verify_status = 'pending', verify_detail = ''
		WHERE id = ? AND (verify_status = '' OR verify_status = 'pending' OR verify_status = 'running')`, jobID)
	if err != nil {
		r.releaseVerifyLease(jobID) // roll back: no ownerless lease
		r.log.Error("verify pending state write failed", "job", jobID, "err", err)
		return false
	}
	return true
}

// releaseVerifyLease drops the artifact lease.
func (r *Runner) releaseVerifyLease(jobID int64) {
	r.mu.Lock()
	delete(r.verifyInFlight, jobID)
	r.mu.Unlock()
}

// enqueueVerification acquires the lease and queues the job. It NEVER
// blocks the backup path: when the queue is full the job lands in
// 'skipped' with the reason (and the lease is released). With no verifier
// configured it writes the explicit skip state instead of queueing into
// the void. Caller is the runJob success path.
func (r *Runner) enqueueVerification(jobID int64, redact func(string) string) {
	redact = r.verifyRedactor(redact)
	if r.verifier == nil {
		r.finishVerification(jobID, "skipped",
			"restore verification is not enabled on this instance (SB_VERIFY_ENABLED; see ADR-004)", redact, nil)
		return
	}
	if !r.acquireVerifyLease(jobID) {
		return
	}
	select {
	case r.verifyQueue <- verifyRequest{jobID: jobID, redact: redact}:
	default:
		r.releaseVerifyLease(jobID)
		r.finishVerification(jobID, "skipped", "verification queue full; run a new backup or verify manually with the recovery kit", redact, nil)
	}
}

// ResumePendingVerifications re-queues verifications that were pending or
// running when the process stopped (P1-06 restart convergence). Called at
// startup after the worker is running. With no verifier configured, the
// transitional states are settled to an explicit skip instead of lingering
// forever (round-2 P2-02).
func (r *Runner) ResumePendingVerifications(ctx context.Context) {
	rows, err := r.authDB.QueryContext(ctx, `
		SELECT id FROM jobs
		WHERE status = 'succeeded' AND verify_status IN ('pending','running')
		ORDER BY id`)
	if err != nil {
		r.log.Error("resume verification query failed", "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close() //nolint:sqlclosecheck // rows are fully consumed and closed BEFORE the write loop (round-2 P2-02): holding a read cursor across writes is the hazard this rule misses
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		r.log.Error("verification sweep iteration", "err", err)
		return
	}

	redactResumed := r.verifyRedactor(pgclientSanitize)
	if r.verifier == nil || r.verifyIdentity == "" {
		reason := "restore verification is not enabled on this instance (SB_VERIFY_ENABLED; see ADR-004)"
		if r.verifier != nil {
			reason = "verification enabled but no age identity provided (SB_VERIFY_IDENTITY_FILE)"
		}
		for _, id := range ids {
			r.finishVerification(id, "skipped", reason, redactResumed, nil)
		}
		return
	}
	for _, id := range ids {
		r.enqueueVerification(id, redactResumed)
	}
}

// verifyRedactor wraps base so the configured verification identity (raw and
// extracted key line) and any global external target credentials are always
// scrubbed before any truncation or persistence.
func (r *Runner) verifyRedactor(base func(string) string) func(string) string {
	var secrets []string
	if r.verifyIdentity != "" {
		secrets = append(secrets, r.verifyIdentity)
		if keyLine := agekey.IdentityKeyLine(r.verifyIdentity); keyLine != "" && keyLine != r.verifyIdentity {
			secrets = append(secrets, keyLine)
		}
	}
	if r.defaultExternalURI != "" {
		secrets = append(secrets, r.defaultExternalURI)
		if ci, err := pgclient.ParseURI(r.defaultExternalURI); err == nil && ci.Password != "" {
			secrets = append(secrets, ci.Password)
		}
	}
	return func(msg string) string {
		if len(secrets) > 0 {
			msg = redactpkg.Secrets(secrets, msg)
		}
		if base != nil {
			msg = base(msg)
		}
		return pgclient.SanitizeMessage(msg)
	}
}

// pgclientSanitize is the redactor for verifications resumed at startup,
// where the originating run's secret list is gone: the shared message
// scrubber still removes credential-shaped substrings.
func pgclientSanitize(msg string) string { return pgclient.SanitizeMessage(msg) }

// verifyFetchDir returns the directory for temporary remote downloads during
// bucket-only verification. Keeping fetched files under the verifier's own
// baseDir isolates them from dumper's staging quota watchdog AND ensures
// verifier.CleanupResidual removes crash residue at startup.
func (r *Runner) verifyFetchDir() string {
	if bd, ok := r.verifier.(interface{ BaseDir() string }); ok && bd.BaseDir() != "" {
		return bd.BaseDir()
	}
	return r.stagingDir
}

// fetchRemoteArtifact retrieves the committed remote ciphertext when the
// local staged copy is gone (bucket-only backup), so the verification chain
// "remote read → hash check → decrypt → restore" can run from the bucket
// alone (round-2 P1-05 remainder). Returns the local path (caller removes
// it) or an error.
func (r *Runner) fetchRemoteArtifact(ctx context.Context, jobID int64) (string, error) {
	var destID sql.NullInt64
	var objKey, sha string
	if err := r.authDB.QueryRow(`
		SELECT destination_id, COALESCE(remote_object_key,''), COALESCE(artifact_sha256,'')
		FROM jobs WHERE id = ?`, jobID).Scan(&destID, &objKey, &sha); err != nil {
		return "", err
	}
	if !destID.Valid || destID.Int64 == 0 || objKey == "" || sha == "" {
		return "", errors.New("no remote object reference to fetch")
	}
	backend, err := r.BuildBackendByID(ctx, destID.Int64)
	if err != nil {
		return "", fmt.Errorf("build backend for remote fetch: %w", err)
	}
	rc, _, err := backend.Get(ctx, objKey)
	if err != nil {
		return "", fmt.Errorf("remote read %s: %w", objKey, err)
	}
	defer rc.Close()
	fetchExt := ".dump.age"
	if strings.HasSuffix(objKey, ".dir.tar.age") {
		fetchExt = ".dir.tar.age"
	}
	local := filepath.Join(r.verifyFetchDir(), fmt.Sprintf("fetch-job%d%s", jobID, fetchExt))
	f, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, rc); err != nil {
		f.Close()
		_ = os.Remove(local) // cleanup on a path whose outcome cannot change the result (errcheck)
		return "", fmt.Errorf("remote download: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(local) // cleanup on a path whose outcome cannot change the result (errcheck)
		return "", err
	}
	return local, nil
}

// fetchRemoteManifest downloads the committed remote manifest to a temp
// file under staging for bucket-only verification runs. Caller removes the
// returned file.
func (r *Runner) fetchRemoteManifest(ctx context.Context, jobID int64) (string, error) {
	var destID sql.NullInt64
	var manKey string
	if err := r.authDB.QueryRow(`
		SELECT destination_id, COALESCE(remote_manifest_key,'')
		FROM jobs WHERE id = ?`, jobID).Scan(&destID, &manKey); err != nil {
		return "", err
	}
	if !destID.Valid || destID.Int64 == 0 || manKey == "" {
		return "", errors.New("no remote manifest reference")
	}
	backend, err := r.BuildBackendByID(ctx, destID.Int64)
	if err != nil {
		return "", fmt.Errorf("build backend for manifest fetch: %w", err)
	}
	rc, _, err := backend.Get(ctx, manKey)
	if err != nil {
		return "", fmt.Errorf("remote manifest read %s: %w", manKey, err)
	}
	defer rc.Close()
	local := filepath.Join(r.verifyFetchDir(), fmt.Sprintf("fetch-job%d.manifest.json", jobID))
	f, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	const maxManifestBytes = 16 << 20 // 16 MiB hard cap on remote manifest (Pi P2-6)
	n, err := io.Copy(f, io.LimitReader(rc, maxManifestBytes+1))
	if err != nil {
		f.Close()
		_ = os.Remove(local) // cleanup on a path whose outcome cannot change the result (errcheck)
		return "", err
	}
	if n > maxManifestBytes {
		f.Close()
		_ = os.Remove(local)
		return "", fmt.Errorf("remote manifest exceeds maximum size of %d bytes", maxManifestBytes)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(local) // cleanup on a path whose outcome cannot change the result (errcheck)
		return "", err
	}
	return local, nil
}

// settleOrRequeue records a pre-run failure: a shutdown becomes a requeue
// ('pending'), anything else an explicit skip with the lease released
// (round-3 R3-P2-02: shutdown must never end in a terminal state).
func (r *Runner) settleOrRequeue(lifeCtx context.Context, req verifyRequest, detail string) {
	r.releaseVerifyLease(req.jobID)
	if lifeCtx.Err() != nil {
		r.finishVerification(req.jobID, "pending",
			"verification interrupted by instance shutdown; re-queued for the next startup", req.redact, nil)
		return
	}
	r.finishVerification(req.jobID, "skipped", detail, req.redact, nil)
}

// runVerification executes one queued verification and persists the result.
func (r *Runner) runVerification(lifeCtx context.Context, req verifyRequest) {
	jobID := req.jobID
	// Atomic claim: only the request that flips pending→running owns the
	// run. A duplicate or already-terminal job affects 0 rows and must NOT
	// re-execute the engine or overwrite a terminal state (round-3 R3-P1-02).
	claim, err := r.authDB.Exec(`
		UPDATE jobs SET verify_status = 'running', verify_detail = ''
		WHERE id = ? AND verify_status = 'pending'`, jobID)
	if err != nil {
		r.log.Error("verify running state write failed", "job", jobID, "err", err)
		r.releaseVerifyLease(jobID)
		return
	}
	if n, _ := claim.RowsAffected(); n == 0 {
		r.releaseVerifyLease(jobID)
		return
	}

	// The whole run — loading, remote fetch included — lives under ONE
	// deadline (round-3 R3-P2-02: the fetch previously escaped the budget).
	vCtx, cancel := context.WithTimeout(lifeCtx, r.verifyTimeout)
	defer cancel()

	ciphertextPath, sha, manifestPath, manifestSHA, dbID, err := r.loadVerifyFacts(jobID)
	if err != nil {
		r.settleOrRequeue(lifeCtx, req, "verification inputs unreadable: "+pgclient.SanitizeMessage(err.Error()))
		return
	}
	fetched := false
	if ciphertextPath == "" || !regularFileExists(ciphertextPath) {
		// Local staging copy missing (pruned, or the reference points at a
		// vanished file): fall back to the committed remote object so
		// bucket-only backups still verify (round-2/3 P1-05).
		local, ferr := r.fetchRemoteArtifact(vCtx, jobID)
		if ferr != nil {
			r.releaseVerifyLease(jobID)
			if lifeCtx.Err() != nil {
				// Shutdown during load/fetch: inconclusive, requeue.
				r.finishVerification(jobID, "pending",
					"verification interrupted by instance shutdown; re-queued for the next startup", req.redact, nil)
				return
			}
			r.finishVerification(jobID, "skipped",
				"staged artifact absent and remote fetch impossible: "+req.redact(ferr.Error()), req.redact, nil)
			return
		}
		ciphertextPath = local
		fetched = true
	}
	defer func() {
		if fetched {
			_ = os.Remove(ciphertextPath) // cleanup on a path whose outcome cannot change the result (errcheck)
		}
		r.releaseVerifyLease(jobID)
	}()

	// The manifest is the ONLY source for the expected-object baseline. If
	// the local copy is missing, fetch the committed remote manifest before
	// giving up (round-3 P1-05: the bucket holds both objects). A manifest
	// that is still missing/unreadable records an honest skip — never a
	// silent downgrade of the checks (round-2 P1-08).
	mb, merr := os.ReadFile(manifestPath)
	if merr != nil {
		if local, ferr := r.fetchRemoteManifest(vCtx, jobID); ferr == nil {
			defer func() { _ = os.Remove(local) }() // always clean up downloaded manifest copy
			if mb2, rerr := os.ReadFile(local); rerr == nil {
				mb = mb2
				merr = nil
			}
		} else if lifeCtx.Err() != nil {
			r.finishVerification(jobID, "pending",
				"verification interrupted by instance shutdown; re-queued for the next startup", req.redact, nil)
			return
		}
	}
	if merr != nil {
		if lifeCtx.Err() != nil {
			r.finishVerification(jobID, "pending",
				"verification interrupted by instance shutdown; re-queued for the next startup", req.redact, nil)
			return
		}
		r.finishVerification(jobID, "skipped",
			"manifest unreadable ("+pgclient.SanitizeMessage(merr.Error())+"); expected-object baseline unavailable — restore the manifest or verify manually with the recovery kit", req.redact, nil)
		return
	}
	if manifestSHA != "" {
		sum := sha256.Sum256(mb)
		gotSHA := hex.EncodeToString(sum[:])
		if gotSHA != manifestSHA {
			msg := fmt.Sprintf("manifest integrity mismatch (want %s, got %s): refusing to verify against tampered manifest", manifestSHA, gotSHA)
			failRes := verifier.Result{Status: verifier.StatusFailed, Detail: msg, ErrorMessage: msg}
			for attempt := 1; attempt <= 3; attempt++ {
				if r.finishVerificationWithNotify(jobID, string(verifier.StatusFailed), msg, req.redact, &failRes) {
					break
				}
				time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
			}
			return
		}
	}
	m, perr := manifest.Unmarshal(mb)
	if perr != nil {
		r.finishVerification(jobID, "skipped",
			"manifest unparseable ("+pgclient.SanitizeMessage(perr.Error())+"); expected-object baseline unavailable", req.redact, nil)
		return
	}
	expectedTables := int64(-1)
	if manifest.HasTableCount(mb) {
		expectedTables = m.Dependencies.TableCount
	}
	var expectedExts []string
	expectedExtVers := make(map[string]string, len(m.Dependencies.Extensions))
	for _, e := range m.Dependencies.Extensions {
		expectedExts = append(expectedExts, e.Name)
		if e.Version != "" {
			expectedExtVers[e.Name] = e.Version
		}
	}
	var sourceTables []verifier.SourceTableBaseline
	for _, ts := range m.Dependencies.TableStats {
		sourceTables = append(sourceTables, verifier.SourceTableBaseline{
			Schema:      ts.Schema,
			Name:        ts.Name,
			RelKind:     ts.RelKind,
			IsPartition: ts.IsPartition,
			EstRows:     ts.EstRows,
			LiveTuples:  ts.LiveTuples,
			SizeBytes:   ts.SizeBytes,
		})
	}
	var sqlChecks []verifier.SQLCheck
	if dbID > 0 {
		chks, cerr := GetDatabaseVerifyChecks(r.authDB, dbID)
		if cerr != nil && !errors.Is(cerr, ErrNotFound) {
			// Do not silently drop configured assertions on corrupted JSON or DB error (Pi P2-4).
			r.finishVerification(jobID, "skipped",
				"configured verify checks unreadable: "+pgclient.SanitizeMessage(cerr.Error()), req.redact, nil)
			return
		}
		sqlChecks = chks
	}
	var jobPlatform string
	_ = r.authDB.QueryRow(`SELECT COALESCE(platform,'') FROM jobs WHERE id = ?`, jobID).Scan(&jobPlatform)
	sourceMajor := 0
	if m.Source.ServerVersion != "" {
		if maj, err := pgclient.ServerMajor(m.Source.ServerVersion); err == nil {
			sourceMajor = maj
		}
	}

	// Resolve per-database vs global external verification routing.
	verifyMode := r.defaultVerifyMode
	if verifyMode == "" {
		verifyMode = "auto"
	}
	var extTarget *verifier.ExternalTarget
	if dbID > 0 {
		vcfg, verr := GetDatabaseVerifyConfig(r.authDB, dbID)
		if verr != nil && !errors.Is(verr, ErrNotFound) {
			r.finishVerification(jobID, "skipped",
				"configured verify routing unreadable: "+pgclient.SanitizeMessage(verr.Error()), req.redact, nil)
			return
		}
		if vcfg != nil {
			if vcfg.Mode != "" && (vcfg.Mode != "auto" || vcfg.TargetID != nil) {
				verifyMode = vcfg.Mode
			}
			if vcfg.TargetID != nil {
				vt, gerr := GetVerifyTarget(r.authDB, r.key, *vcfg.TargetID)
				if gerr != nil {
					r.finishVerification(jobID, "skipped",
						fmt.Sprintf("configured external verify target #%d unreadable: %s", *vcfg.TargetID, pgclient.SanitizeMessage(gerr.Error())), req.redact, nil)
					return
				}
				plainURI, derr := crypto.Decrypt(r.key, vt.ConnEncrypted)
				if derr != nil {
					r.finishVerification(jobID, "skipped",
						"decrypt external verify target credentials failed", req.redact, nil)
					return
				}
				ci, perr := pgclient.ParseURI(string(plainURI))
				if perr != nil {
					r.finishVerification(jobID, "skipped",
						"parse external verify target URI failed: "+pgclient.SanitizeMessage(perr.Error()), req.redact, nil)
					return
				}
				// Ensure external target credentials are always redacted from any output.
				extSecrets := []string{string(plainURI)}
				if ci.Password != "" {
					extSecrets = append(extSecrets, ci.Password)
				}
				origRedact := req.redact
				req.redact = func(msg string) string {
					return origRedact(redactpkg.Secrets(extSecrets, msg))
				}
				extTarget = &verifier.ExternalTarget{
					Name:          vt.Name,
					Conn:          ci,
					AllowSameHost: vt.AllowSameHost,
					InstanceID:    r.instanceID,
				}
			}
		}
	}
	if extTarget == nil && r.defaultExternalURI != "" {
		if ci, perr := pgclient.ParseURI(r.defaultExternalURI); perr == nil {
			extTarget = &verifier.ExternalTarget{
				Name:          "env-default",
				Conn:          ci,
				AllowSameHost: false,
				InstanceID:    r.instanceID,
			}
		}
	}
	var managedConns []*pgclient.ConnInfo
	if extTarget != nil && !extTarget.AllowSameHost {
		conns, cerr := ListAllActiveDatabaseConns(r.authDB, r.key)
		if cerr != nil {
			r.finishVerification(jobID, "skipped",
				"refusing external verification: anti-self-target check could not read all managed databases: "+pgclient.SanitizeMessage(cerr.Error()),
				req.redact, nil)
			return
		}
		managedConns = conns
	}

	restoreJobs := 1
	if dbID > 0 {
		if opts, oerr := GetDatabaseBackupOptions(r.authDB, dbID); oerr == nil && opts.RestoreJobs >= 1 {
			restoreJobs = opts.RestoreJobs
		}
	}

	res := r.verifier.Verify(vCtx, verifier.Input{
		CiphertextPath:            ciphertextPath,
		SHA256Hex:                 sha,
		Identity:                  r.verifyIdentity,
		ExpectedTables:            expectedTables,
		ExpectedExtensions:        expectedExts,
		ExpectedExtensionVersions: expectedExtVers,
		Platform:                  jobPlatform,
		SourceMajor:               sourceMajor,
		MinRestoreMajor:           m.Backup.MinRestoreMajor,
		ClientMajor:               m.Backup.ToolVersions.ClientMajor,
		StandardConformingStrings: m.Dependencies.StandardConformingStrings,
		Roles:                     m.Dependencies.Roles,
		SourcePhysicalBytes:       m.Source.PhysicalSizeBytes,
		HasLargeObjects:           m.Dependencies.HasLargeObjects,
		HasForeignTables:          m.Dependencies.HasForeignTables,
		SourceTables:              sourceTables,
		SQLChecks:                 sqlChecks,
		JobID:                     jobID,
		VerifyMode:                verifyMode,
		ExternalTarget:            extTarget,
		ManagedConns:              managedConns,
		ArchiveFormat:             m.Backup.ArchiveFormat,
		RestoreJobs:               restoreJobs,
		ExcludedDataTables:        m.Selection.ExcludeTableData,
		Timeout:                   r.verifyTimeout,
	})
	// A run cut short by INSTANCE SHUTDOWN (not by its own timeout) is
	// inconclusive: record it back to 'pending' so the next startup re-queues
	// it, instead of leaving a misleading failed/verified state (P1-06
	// restart convergence).
	if vCtx.Err() != nil && lifeCtx.Err() != nil {
		r.finishVerification(jobID, "pending",
			"verification interrupted by instance shutdown; re-queued for the next startup", req.redact, nil)
		return
	}
	switch res.Status {
	case verifier.StatusFailed, verifier.StatusUnsupported:
		// The terminal failure and its notification commit as ONE
		// transaction, retried as a whole (round-2 review R2-P2-01: a
		// transient SQLite failure must not discard an already-computed
		// result — but atomicity is never split to force it through).
		committed := false
		for attempt := 1; attempt <= 3; attempt++ {
			if r.finishVerificationWithNotify(jobID, string(res.Status), res.Detail, req.redact, &res) {
				committed = true
				break
			}
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
		if !committed {
			// Startup convergence re-queues the verification and the
			// scheduler reconciliation covers the notification — never emit
			// a notification for state that was not persisted (P1-03).
			return
		}
	default:
		r.finishVerification(jobID, string(res.Status), res.Detail, req.redact, &res)
	}

	if res.Pass() {
		r.log.Info("restore verification passed", "job", jobID, "tables", res.TablesFound, "rows", res.RowsFound, "profile", verifyProfileOf(res))
	} else {
		r.log.Warn("restore verification did not pass", "job", jobID, "status", res.Status, "detail", req.redact(res.Detail))
	}
}

// verifyProfileOf derives the persisted verify_profile from the result's
// explicit profile or server version evidence — never a constant (round-2 P1-08).
func verifyProfileOf(res verifier.Result) string {
	if res.Profile != "" {
		return res.Profile
	}
	return verifier.ProfileName(res.ServerVersion)
}

// loadVerifyFacts reads what the verifier needs from the job row.
func (r *Runner) loadVerifyFacts(jobID int64) (ciphertextPath, sha, manifestPath, manifestSHA string, databaseID int64, err error) {
	err = r.authDB.QueryRow(`
		SELECT COALESCE(artifact_path,''), COALESCE(artifact_sha256,''),
		       COALESCE(manifest_path,''), COALESCE(manifest_sha256,''), database_id
		FROM jobs WHERE id = ?`, jobID).
		Scan(&ciphertextPath, &sha, &manifestPath, &manifestSHA, &databaseID)
	return
}

func redactVerifyReport(rep *verifier.VerifyReport, redact func(string) string) *verifier.VerifyReport {
	if rep == nil || redact == nil {
		return rep
	}
	cp := *rep
	redactSlice := func(in []string) []string {
		if len(in) == 0 {
			return nil
		}
		out := make([]string, len(in))
		for i, s := range in {
			out[i] = redact(s)
		}
		return out
	}
	cp.TableCountBasis = redact(cp.TableCountBasis)
	cp.MissingObjects = redactSlice(cp.MissingObjects)
	cp.InvalidIndexes = redactSlice(cp.InvalidIndexes)
	cp.Warnings = redactSlice(cp.Warnings)
	cp.Rows.EmptyViolations = redactSlice(cp.Rows.EmptyViolations)
	if len(cp.SQLChecks) > 0 {
		out := make([]verifier.SQLCheckResult, len(cp.SQLChecks))
		for i, c := range cp.SQLChecks {
			c.Detail = redact(c.Detail)
			c.Error = redact(c.Error)
			out[i] = c
		}
		cp.SQLChecks = out
	}
	return &cp
}

func serializeVerifyReport(res *verifier.Result, redact func(string) string) string {
	if res == nil || res.Report == nil {
		return ""
	}
	// Redact individual string values BEFORE JSON marshaling so secrets
	// containing JSON metacharacters or matching key names can never corrupt
	// the persisted JSON document (Codex Review P2-5).
	sanitized := redactVerifyReport(res.Report, redact)
	b, err := verifier.MarshalReportBounded(sanitized, verifier.MaxReportBytes)
	if err != nil {
		return ""
	}
	return string(b)
}

// finishVerification persists a terminal verification state. Detail is
// redacted through the originating run's secret list before storage
// (P2-02). A nil res keeps the numeric columns untouched (skipped states).
// The write retries a bounded number of times; a persistent failure leaves
// the job in its transitional state, which startup convergence re-queues
// (round-2 P2-02: write-failure convergence).
func (r *Runner) finishVerification(jobID int64, status, detail string, redact func(string) string, res *verifier.Result) {
	detail = redactpkg.TruncateRunes(redact(detail), 2000)
	var q string
	var args []any
	if res == nil {
		q = `UPDATE jobs SET verify_status = ?, verify_detail = ? WHERE id = ?`
		args = []any{status, detail, jobID}
	} else {
		repJSON := serializeVerifyReport(res, redact)
		q = `UPDATE jobs SET verify_status = ?, verify_detail = ?,
		  verify_tables = ?, verify_rows = ?, verify_duration_secs = ?,
		  verify_profile = ?, verify_report = ?
		WHERE id = ?`
		args = []any{status, detail, res.TablesFound, res.RowsFound,
			res.Duration.Seconds(), verifyProfileOf(*res), repJSON, jobID}
	}
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err = r.authDB.Exec(q, args...); err == nil {
			return
		}
		time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
	}
	r.log.Error("verify state write failed after retries; job stays transitional for startup convergence",
		"job", jobID, "wanted_status", status, "err", err)
}

// finishVerificationWithNotify persists a terminal verification failure and
// its notification in ONE transaction (round-1 review P1-03: separate writes
// left a crash window with a failed state and no notification, and let a
// notification be emitted for state that never persisted). Returns false
// when the transaction did not commit.
func (r *Runner) finishVerificationWithNotify(jobID int64, status, detail string, redact func(string) string, res *verifier.Result) bool {
	detail = redactpkg.TruncateRunes(redact(detail), 2000)
	repJSON := serializeVerifyReport(res, redact)
	tx, err := r.authDB.Begin()
	if err != nil {
		r.log.Error("verify failure tx begin failed", "job", jobID, "err", err)
		return false
	}
	defer tx.Rollback()
	var dbID int64
	var dbName string
	if err := tx.QueryRow(`
		SELECT j.database_id, COALESCE(d.name, '') FROM jobs j
		LEFT JOIN databases d ON d.id = j.database_id
		WHERE j.id = ?`, jobID).Scan(&dbID, &dbName); err != nil {
		r.log.Error("verify failure tx lookup failed", "job", jobID, "err", err)
		return false
	}
	if _, err := tx.Exec(`
		UPDATE jobs SET verify_status = ?, verify_detail = ?,
		  verify_tables = ?, verify_rows = ?, verify_duration_secs = ?,
		  verify_profile = ?, verify_report = ?
		WHERE id = ?`, status, detail, res.TablesFound, res.RowsFound,
		res.Duration.Seconds(), verifyProfileOf(*res), repJSON, jobID); err != nil {
		r.log.Error("verify failure state write failed", "job", jobID, "err", err)
		return false
	}
	if err := outbox.EnqueueTx(context.Background(), tx, outbox.Event{
		EventID:      fmt.Sprintf("verification_failed:job:%d", jobID),
		EventType:    outbox.EventVerificationFailed,
		DatabaseID:   dbID,
		DatabaseName: dbName,
		Payload: map[string]any{
			"event":         "verification_failed",
			"job_id":        jobID,
			"database":      dbName,
			"verify_status": status,
			"detail":        truncate(detail, 300),
		},
	}, time.Now()); err != nil {
		r.log.Error("outbox enqueue for verification failure failed", "job", jobID, "err", err)
		return false
	}
	if err := tx.Commit(); err != nil {
		r.log.Error("verify failure tx commit failed", "job", jobID, "err", err)
		return false
	}
	return true
}

// verifyBusy reports whether a verification for the job may be reading its
// staged artifact right now OR is queued to do so — local pruning and
// remote retention must skip such jobs (P1-09 file lease).
func (r *Runner) verifyBusy(jobID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.verifyInFlight[jobID]
}
