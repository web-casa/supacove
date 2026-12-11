// Package jobs — destination CRUD (BYOS configuration) with encrypted
// secrets (protocol B) and the backend factory (round-trip through
// internal/storage).
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/storage"
)

const secretEnvelopeV2Prefix = "sbv2:"

type secretEnvelopeV2 struct {
	Secret     string `json:"secret"`
	Passphrase string `json:"passphrase,omitempty"`
}

func encodeDestinationSecret(secret, passphrase string) ([]byte, error) {
	if passphrase == "" && !strings.HasPrefix(secret, secretEnvelopeV2Prefix) {
		return []byte(secret), nil
	}
	raw, err := json.Marshal(secretEnvelopeV2{Secret: secret, Passphrase: passphrase}) //nolint:gosec // G117: marshaled exclusively for immediate AES-GCM encryption at rest; never logged or serialized to API
	if err != nil {
		return nil, err
	}
	return append([]byte(secretEnvelopeV2Prefix), raw...), nil
}

func decodeDestinationSecret(plain []byte) (secret, passphrase string, err error) {
	if rest, ok := strings.CutPrefix(string(plain), secretEnvelopeV2Prefix); ok {
		var env secretEnvelopeV2
		if err := json.Unmarshal([]byte(rest), &env); err == nil && (env.Secret != "" || env.Passphrase != "") {
			return env.Secret, env.Passphrase, nil
		}
		// Backwards compatibility: if a legacy raw secret literally started with
		// "sbv2:" (and is not a valid envelope), return it verbatim.
		return string(plain), "", nil
	}
	return string(plain), "", nil
}

// DestinationView is the API-safe destination (no secrets).
type DestinationView struct {
	ID                  int64  `json:"id"`
	Name                string `json:"name"`
	Platform            string `json:"platform"`
	Endpoint            string `json:"endpoint"`
	Region              string `json:"region"`
	Bucket              string `json:"bucket"`
	Prefix              string `json:"prefix"`
	AuthMode            string `json:"authMode"`
	HostKey             string `json:"hostKey"`
	InsecureSkipHostKey bool   `json:"insecureSkipHostKey"`
	VerifyReadback      bool   `json:"verifyReadback"`
	KeepRemote          int    `json:"keepRemote"`
	KeepDays            int    `json:"keepDays"`
	CreatedAt           int64  `json:"createdAt"`
	UpdatedAt           int64  `json:"updatedAt"`
}

// Destination is the full destination including the DECRYPTED secret —
// exists only inside the process, never serialized to the API.
type Destination struct {
	ID                  int64
	Name                string
	Platform            string
	Endpoint            string
	Region              string
	Bucket              string
	Prefix              string
	AccessKey           string
	SecretKey           string
	AuthMode            string
	HostKey             string
	Passphrase          string
	InsecureSkipHostKey bool
	VerifyReadback      bool
	KeepRemote          int
	KeepDays            int
	CreatedAt           int64
	UpdatedAt           int64
}

// View returns the API-safe projection.
func (d *Destination) View() *DestinationView {
	return &DestinationView{
		ID: d.ID, Name: d.Name, Platform: d.Platform, Endpoint: d.Endpoint,
		Region: d.Region, Bucket: d.Bucket, Prefix: d.Prefix,
		AuthMode: d.AuthMode, HostKey: d.HostKey,
		InsecureSkipHostKey: d.InsecureSkipHostKey,
		VerifyReadback:      d.VerifyReadback, KeepRemote: d.KeepRemote,
		KeepDays: d.KeepDays, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
	}
}

// StorageConfig builds the storage-layer configuration.
func (d *Destination) StorageConfig() storage.Config {
	return storage.Config{
		Platform:            d.Platform,
		Endpoint:            d.Endpoint,
		Region:              d.Region,
		Bucket:              d.Bucket,
		Prefix:              d.Prefix,
		AccessKey:           d.AccessKey,
		SecretKey:           d.SecretKey,
		AuthMode:            d.AuthMode,
		HostKey:             d.HostKey,
		Passphrase:          d.Passphrase,
		InsecureSkipHostKey: d.InsecureSkipHostKey,
	}
}

// Secrets returns every sensitive credential value (including passphrase and
// individual PEM lines for SSH private keys) for redaction.
func (d *Destination) Secrets() []string {
	out := make([]string, 0, 4)
	if d.SecretKey != "" {
		out = append(out, d.SecretKey)
		if strings.Contains(d.SecretKey, "\n") {
			for _, line := range strings.Split(d.SecretKey, "\n") {
				trimmed := strings.TrimSpace(line)
				if len(trimmed) >= 12 && !strings.HasPrefix(trimmed, "-----") {
					out = append(out, trimmed)
				}
			}
		}
	}
	if d.Passphrase != "" {
		out = append(out, d.Passphrase)
	}
	if d.AccessKey != "" {
		out = append(out, d.AccessKey)
	}
	return out
}

const destColumns = `id, name, platform, endpoint, region, bucket, prefix,
	access_key, secret_encrypted, auth_mode, host_key, insecure_skip_host_key,
	verify_readback, keep_remote, keep_days, created_at, updated_at`

var ErrDestinationNotFound = errors.New("destination not found")
var ErrDestinationNameExists = errors.New("destination name already exists")

// ErrDestinationInUse refuses deleting a destination that databases still
// point at: their backups would fail from then on.
var ErrDestinationInUse = errors.New("destination is still assigned to a database")

// CreateDestination validates, live-tests, then stores a new destination.
// The live diagnostic test runs BEFORE the INSERT: an unreachable or
// misconfigured destination is never recorded.
func (r *Runner) CreateDestination(ctx context.Context, in Destination, verify bool) (int64, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		return 0, errors.New("name must be 1-100 characters")
	}
	cfg := in.StorageConfig()
	if err := cfg.Validate(); err != nil {
		return 0, err
	}
	if verify {
		backend, err := storage.NewBackend(ctx, cfg, r.log)
		if err != nil {
			return 0, err
		}
		if cl, ok := backend.(io.Closer); ok {
			defer func() { _ = cl.Close() }()
		}
		if diag, ok := backend.(storage.DiagnosticTester); ok {
			if err := diag.DiagnosticTest(ctx); err != nil {
				return 0, err
			}
		}
	}
	plainSecret, err := encodeDestinationSecret(cfg.SecretKey, cfg.Passphrase)
	if err != nil {
		return 0, err
	}
	enc, err := crypto.Encrypt(r.key, plainSecret)
	if err != nil {
		return 0, err
	}
	var id int64
	err = r.authDB.QueryRowContext(ctx,
		`INSERT INTO destinations (name, platform, endpoint, region, bucket, prefix,
		    access_key, secret_encrypted, auth_mode, host_key, insecure_skip_host_key,
		    verify_readback, keep_remote, keep_days, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, strftime('%s','now'), strftime('%s','now'))
		 RETURNING id`,
		in.Name, cfg.Platform, cfg.Endpoint, cfg.Region, cfg.Bucket, cfg.Prefix,
		cfg.AccessKey, enc, cfg.AuthMode, cfg.HostKey, boolToInt(cfg.InsecureSkipHostKey),
		boolToInt(in.VerifyReadback),
		clampKeep(in.KeepRemote, 1), maxInt(in.KeepDays, 0)).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "idx_destinations_name_live") ||
			strings.Contains(err.Error(), "UNIQUE constraint failed: destinations.name") {
			return 0, ErrDestinationNameExists
		}
		return 0, err
	}
	return id, nil
}

// GetDestination loads one destination WITH the decrypted secret.
func (r *Runner) GetDestination(ctx context.Context, id int64) (*Destination, error) {
	var d Destination
	var enc string
	var verify, skipHK int
	err := r.authDB.QueryRowContext(ctx,
		`SELECT `+destColumns+` FROM destinations WHERE id = ? AND deleted_at IS NULL`, id).
		Scan(&d.ID, &d.Name, &d.Platform, &d.Endpoint, &d.Region, &d.Bucket, &d.Prefix,
			&d.AccessKey, &enc, &d.AuthMode, &d.HostKey, &skipHK,
			&verify, &d.KeepRemote, &d.KeepDays, &d.CreatedAt, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDestinationNotFound
	}
	if err != nil {
		return nil, err
	}
	plain, err := crypto.Decrypt(r.key, enc)
	if err != nil {
		return nil, errors.New("destination secret unreadable — the master secret changed; re-create the destination")
	}
	secret, passphrase, err := decodeDestinationSecret(plain)
	if err != nil {
		return nil, errors.New("destination secret envelope unreadable; re-create the destination")
	}
	d.SecretKey = secret
	d.Passphrase = passphrase
	d.InsecureSkipHostKey = skipHK == 1
	d.VerifyReadback = verify == 1
	return &d, nil
}

// ListDestinations returns all live destinations (no secrets).
func (r *Runner) ListDestinations(ctx context.Context) ([]*DestinationView, error) {
	rows, err := r.authDB.QueryContext(ctx, `
		SELECT id, name, platform, endpoint, region, bucket, prefix,
		       auth_mode, host_key, insecure_skip_host_key,
		       verify_readback, keep_remote, keep_days, created_at, updated_at
		FROM destinations WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DestinationView
	for rows.Next() {
		d := &DestinationView{}
		var skipHK int
		if err := rows.Scan(&d.ID, &d.Name, &d.Platform, &d.Endpoint, &d.Region,
			&d.Bucket, &d.Prefix, &d.AuthMode, &d.HostKey, &skipHK,
			&d.VerifyReadback, &d.KeepRemote, &d.KeepDays,
			&d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, err
		}
		d.InsecureSkipHostKey = skipHK == 1
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDestination soft-deletes, refusing while an upload for this
// destination is in flight (round-2 phase-2 review pattern: atomic guard)
// or while a database is still assigned to it. Both guards sit in the same
// UPDATE, so a concurrent assignment cannot slip in between.
func (r *Runner) DeleteDestination(ctx context.Context, id int64) error {
	res, err := r.authDB.ExecContext(ctx, `
		UPDATE destinations SET
		  name = name || ' (deleted #' || id || '-' || lower(hex(randomblob(6))) || ')',
		  deleted_at = strftime('%s','now'), updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM databases
		                  WHERE databases.destination_id = destinations.id
		                  AND databases.deleted_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM jobs
		                  WHERE jobs.destination_id = destinations.id
		                  AND jobs.status IN ('pending','running'))`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var live, assigned int
		if err := r.authDB.QueryRowContext(ctx, `
			SELECT (SELECT COUNT(*) FROM destinations WHERE id = ? AND deleted_at IS NULL),
			       (SELECT COUNT(*) FROM databases WHERE destination_id = ? AND deleted_at IS NULL)`,
			id, id).Scan(&live, &assigned); err == nil && live == 1 {
			if assigned > 0 {
				return ErrDestinationInUse
			}
			return errors.New("an upload for this destination is in flight")
		}
		return ErrDestinationNotFound
	}
	return nil
}

// DestinationForDatabase resolves the destination assigned to a database,
// or nil when none is assigned (local-only mode).
func (r *Runner) DestinationForDatabase(ctx context.Context, dbID int64) (*Destination, error) {
	var destID sql.NullInt64
	if err := r.authDB.QueryRowContext(ctx,
		`SELECT destination_id FROM databases WHERE id = ? AND deleted_at IS NULL`, dbID).
		Scan(&destID); err != nil {
		return nil, err
	}
	if !destID.Valid {
		return nil, nil
	}
	return r.GetDestination(ctx, destID.Int64)
}

// BuildBackend constructs (and caches) the storage backend for a
// destination. Caching is keyed by destination ID; destination rows are
// create/delete only (no edit in v1), so a cached client never goes stale.
// Tests can replace the factory via SetBackendFactory.
func (r *Runner) BuildBackend(ctx context.Context, dest *Destination) (storage.Backend, error) {
	r.destMu.Lock()
	if r.destStopped {
		r.destMu.Unlock()
		return nil, errors.New("runner is stopped")
	}
	if b, ok := r.destBackends[dest.ID]; ok {
		r.destMu.Unlock()
		return b, nil
	}
	factory := r.backendFactory
	r.destMu.Unlock()

	if factory == nil {
		return nil, errors.New("backend factory not initialized")
	}
	b, err := factory(ctx, dest)
	if err != nil {
		return nil, err
	}
	r.destMu.Lock()
	if r.destStopped {
		r.destMu.Unlock()
		if cl, ok := b.(io.Closer); ok {
			_ = cl.Close()
		}
		return nil, errors.New("runner is stopped")
	}
	if existing, ok := r.destBackends[dest.ID]; ok {
		r.destMu.Unlock()
		if cl, ok := b.(io.Closer); ok {
			_ = cl.Close()
		}
		return existing, nil
	}
	r.destBackends[dest.ID] = b
	r.destMu.Unlock()
	return b, nil
}

// SetBackendFactory overrides backend construction. Must be called before
// Start (round-3 review P1-09: concurrent first access raced on an
// uninitialized factory).
func (r *Runner) SetBackendFactory(f func(ctx context.Context, dest *Destination) (storage.Backend, error)) {
	r.destMu.Lock()
	defer r.destMu.Unlock()
	r.backendFactory = f
}

// AssignDestination attaches (or clears) a destination on a database.
// Refused while a job for the database is active.
func (r *Runner) AssignDestination(ctx context.Context, dbID, destID int64) error {
	if destID != 0 {
		if _, err := r.GetDestination(ctx, destID); err != nil {
			return err
		}
	}
	var destParam any // NULL clears the assignment (round-3 review P2-01)
	if destID != 0 {
		destParam = destID
	}
	// The destination must still be live WHEN the row is written: the check
	// above and this UPDATE are separate statements, and a delete landing
	// between them would otherwise bind the database to a deleted
	// destination. Clearing (NULL) needs no such condition.
	res, err := r.authDB.ExecContext(ctx, `
		UPDATE databases SET destination_id = ?1, updated_at = strftime('%s','now')
		WHERE id = ?2 AND deleted_at IS NULL
		  AND (?1 IS NULL OR EXISTS (SELECT 1 FROM destinations
		                             WHERE destinations.id = ?1
		                             AND destinations.deleted_at IS NULL))
		  AND NOT EXISTS (SELECT 1 FROM jobs
		                  WHERE jobs.database_id = databases.id
		                  AND jobs.status IN ('pending','running'))`, destParam, dbID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if destID != 0 {
			if _, gerr := r.GetDestination(ctx, destID); gerr != nil {
				return gerr // deleted in the meantime
			}
		}
		return errors.New("database not found or a job is active")
	}
	return nil
}

func clampKeep(v, min int) int {
	if v < min {
		return min
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
