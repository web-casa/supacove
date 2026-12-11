package jobs

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/pgclient"
)

var instanceIDHexRe = regexp.MustCompile(`^[0-9a-f]{8}$`)

// ErrInUse indicates a target is still referenced by active databases.
var ErrInUse = errors.New("resource in use")

// VerifyTarget is a reusable external PostgreSQL verification instance.
// Credentials are encrypted with the instance master key and never exposed.
type VerifyTarget struct {
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	Host          string   `json:"host"`
	Port          string   `json:"port"`
	DBName        string   `json:"dbname"`
	SSLMode       string   `json:"sslMode"`
	ServerVersion string   `json:"serverVersion"`
	ServerMajor   int      `json:"serverMajor"`
	AvailableExts []string `json:"availableExts"`
	IsSuperuser   bool     `json:"isSuperuser"`
	AllowSameHost bool     `json:"allowSameHost"`
	DataAckAt     int64    `json:"dataAckAt"`
	CreatedAt     int64    `json:"createdAt"`
	UpdatedAt     int64    `json:"updatedAt"`
	ConnEncrypted string   `json:"-"`
}

// DatabaseVerifyConfig controls how restore verification routes for a database.
type DatabaseVerifyConfig struct {
	Mode     string `json:"mode"`               // "auto" | "embedded" | "external"
	TargetID *int64 `json:"targetId,omitempty"` // optional external verify_targets.id
}

// EnsureInstanceID returns a persistent 8-hex-character instance identifier
// stored in the settings table so external verifier temp DBs and orphan sweeps
// are scoped strictly to this SupaCove instance (Pi Review P1-4).
func EnsureInstanceID(dbh *sql.DB) (string, error) {
	var id string
	err := dbh.QueryRow(`SELECT value FROM settings WHERE key = 'instance_id'`).Scan(&id)
	if err == nil && instanceIDHexRe.MatchString(id) {
		return id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id = hex.EncodeToString(raw[:])
	if _, err := dbh.Exec(`
		INSERT INTO settings (key, value) VALUES ('instance_id', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value WHERE length(value) <> 8`, id); err != nil {
		return "", err
	}
	if err := dbh.QueryRow(`SELECT value FROM settings WHERE key = 'instance_id'`).Scan(&id); err != nil {
		return "", err
	}
	if !instanceIDHexRe.MatchString(id) {
		return "", fmt.Errorf("stored instance_id %q is not 8 lowercase hex characters", id)
	}
	return id, nil
}

func hydrateVerifyTargetConn(t *VerifyTarget, masterKey []byte) {
	if len(masterKey) == 0 || t.ConnEncrypted == "" {
		return
	}
	plain, err := crypto.Decrypt(masterKey, t.ConnEncrypted)
	if err != nil {
		return
	}
	ci, err := pgclient.ParseURI(string(plain))
	if err != nil {
		return
	}
	t.Host = ci.Host
	t.Port = ci.Port
	t.DBName = ci.DBName
}

func scanVerifyTarget(scan func(dest ...any) error, masterKey []byte) (*VerifyTarget, error) {
	t := &VerifyTarget{}
	var extsJSON string
	var isSuper, allowSame int
	if err := scan(&t.ID, &t.Name, &t.ConnEncrypted, &t.SSLMode, &t.ServerVersion,
		&t.ServerMajor, &extsJSON, &isSuper, &allowSame, &t.DataAckAt, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return nil, err
	}
	t.IsSuperuser = isSuper != 0
	t.AllowSameHost = allowSame != 0
	if extsJSON != "" {
		_ = json.Unmarshal([]byte(extsJSON), &t.AvailableExts)
	}
	if t.AvailableExts == nil {
		t.AvailableExts = []string{}
	}
	hydrateVerifyTargetConn(t, masterKey)
	return t, nil
}

const verifyTargetColumns = `id, name, conn_encrypted, sslmode, server_version,
	server_major, available_exts, is_superuser, allow_same_host, data_ack_at,
	created_at, updated_at`

// ListVerifyTargets returns all active external verification targets.
func ListVerifyTargets(dbh *sql.DB, masterKey []byte) ([]*VerifyTarget, error) {
	rows, err := dbh.Query(`SELECT ` + verifyTargetColumns + ` FROM verify_targets WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*VerifyTarget
	for rows.Next() {
		t, err := scanVerifyTarget(rows.Scan, masterKey)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetVerifyTarget loads one active external verification target.
func GetVerifyTarget(dbh *sql.DB, masterKey []byte, id int64) (*VerifyTarget, error) {
	t, err := scanVerifyTarget(func(dest ...any) error {
		return dbh.QueryRow(`SELECT `+verifyTargetColumns+` FROM verify_targets WHERE id = ? AND deleted_at IS NULL`, id).Scan(dest...)
	}, masterKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// CreateVerifyTarget persists a pre-probed external verification target.
func CreateVerifyTarget(dbh *sql.DB, masterKey []byte, name, connURI, sslMode, serverVersion string, serverMajor int, availableExts []string, isSuperuser, allowSameHost bool, dataAckAt int64) (*VerifyTarget, error) {
	enc, err := crypto.Encrypt(masterKey, []byte(connURI))
	if err != nil {
		return nil, err
	}
	if availableExts == nil {
		availableExts = []string{}
	}
	extsB, err := json.Marshal(availableExts)
	if err != nil {
		return nil, err
	}
	supInt := 0
	if isSuperuser {
		supInt = 1
	}
	sameInt := 0
	if allowSameHost {
		sameInt = 1
	}
	res, err := dbh.Exec(`
		INSERT INTO verify_targets (name, conn_encrypted, sslmode, server_version, server_major,
			available_exts, is_superuser, allow_same_host, data_ack_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, strftime('%s','now'), strftime('%s','now'))`,
		name, enc, sslMode, serverVersion, serverMajor, string(extsB), supInt, sameInt, dataAckAt)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return GetVerifyTarget(dbh, masterKey, id)
}

// UpdateVerifyTargetProbe refreshes cached probe metadata on a verify target.
func UpdateVerifyTargetProbe(dbh *sql.DB, id int64, serverVersion string, serverMajor int, availableExts []string, isSuperuser bool) error {
	if availableExts == nil {
		availableExts = []string{}
	}
	extsB, err := json.Marshal(availableExts)
	if err != nil {
		return err
	}
	supInt := 0
	if isSuperuser {
		supInt = 1
	}
	_, err = dbh.Exec(`
		UPDATE verify_targets
		SET server_version = ?, server_major = ?, available_exts = ?, is_superuser = ?, updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL`,
		serverVersion, serverMajor, string(extsB), supInt, id)
	return err
}

// DeleteVerifyTarget soft-deletes an unused verify target, renaming its live
// name to free the unique slot (matching destinations/databases convention).
func DeleteVerifyTarget(dbh *sql.DB, id int64) error {
	res, err := dbh.Exec(`
		UPDATE verify_targets SET
		  name = name || ' (deleted #' || id || '-' || lower(hex(randomblob(6))) || ')',
		  deleted_at = strftime('%s','now'), updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM databases WHERE verify_target_id = verify_targets.id AND deleted_at IS NULL
		  )`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if err := dbh.QueryRow(`SELECT COUNT(*) FROM verify_targets WHERE id = ? AND deleted_at IS NULL`, id).Scan(&exists); err == nil && exists == 1 {
			return ErrInUse
		}
		return ErrNotFound
	}
	return nil
}

// GetDatabaseVerifyConfig loads a database's verify routing mode and optional target id.
func GetDatabaseVerifyConfig(dbh *sql.DB, dbID int64) (*DatabaseVerifyConfig, error) {
	var mode string
	var targetID sql.NullInt64
	err := dbh.QueryRow(`
		SELECT COALESCE(verify_mode,'auto'), verify_target_id
		FROM databases WHERE id = ? AND deleted_at IS NULL`, dbID).
		Scan(&mode, &targetID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	cfg := &DatabaseVerifyConfig{Mode: mode}
	if targetID.Valid {
		v := targetID.Int64
		cfg.TargetID = &v
	}
	return cfg, nil
}

// SetDatabaseVerifyConfig validates and atomically updates a database's verify
// routing config, preventing a concurrent DeleteVerifyTarget from binding a
// soft-deleted target (Codex Review P2-6).
func SetDatabaseVerifyConfig(dbh *sql.DB, dbID int64, mode string, targetID *int64) (*DatabaseVerifyConfig, error) {
	mode = strings.TrimSpace(mode)
	switch mode {
	case "auto", "embedded", "external":
	default:
		return nil, fmt.Errorf("mode must be one of auto, embedded, external")
	}
	var tArg any
	if targetID != nil {
		tArg = *targetID
	}
	res, err := dbh.Exec(`
		UPDATE databases
		SET verify_mode = ?, verify_target_id = ?, updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL
		  AND (? IS NULL OR EXISTS (
		      SELECT 1 FROM verify_targets WHERE id = ? AND deleted_at IS NULL
		  ))`, mode, tArg, dbID, tArg, tArg)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var dbExists int
		if err := dbh.QueryRow(`SELECT COUNT(*) FROM databases WHERE id = ? AND deleted_at IS NULL`, dbID).Scan(&dbExists); err != nil {
			return nil, err
		}
		if dbExists == 0 {
			return nil, ErrNotFound
		}
		if targetID != nil {
			return nil, fmt.Errorf("verify target %d not found", *targetID)
		}
		return nil, ErrNotFound
	}
	return GetDatabaseVerifyConfig(dbh, dbID)
}

// ListAllActiveDatabaseConns decrypts and returns ConnInfo for every active
// managed database (used for fail-closed anti-self-target checks against all
// managed DBs; Pi Review P1-2, P1-5).
func ListAllActiveDatabaseConns(dbh *sql.DB, masterKey []byte) ([]*pgclient.ConnInfo, error) {
	rows, err := dbh.Query(`SELECT id, conn_encrypted FROM databases WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pgclient.ConnInfo
	for rows.Next() {
		var dbID int64
		var enc string
		if err := rows.Scan(&dbID, &enc); err != nil {
			return nil, err
		}
		plain, derr := crypto.Decrypt(masterKey, enc)
		if derr != nil {
			return nil, fmt.Errorf("cannot decrypt managed database #%d URI for anti-self-target check: %w", dbID, derr)
		}
		ci, perr := pgclient.ParseURI(string(plain))
		if perr != nil {
			return nil, fmt.Errorf("cannot parse managed database #%d URI for anti-self-target check: %w", dbID, perr)
		}
		out = append(out, ci)
	}
	return out, rows.Err()
}
