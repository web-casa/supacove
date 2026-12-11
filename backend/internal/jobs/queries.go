// Package jobs — data-access helpers shared by the API handlers.
package jobs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"

	"github.com/web-casa/supacove/backend/internal/verifier"
)

// regularFileExists reports whether path exists as a readable regular file.
func regularFileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// Task is the API-safe view of a job row.
type Task struct {
	ID              int64  `json:"id"`
	DatabaseID      int64  `json:"databaseId"`
	Status          string `json:"status"`
	Attempt         int64  `json:"attempt"`
	ErrorClass      string `json:"errorClass,omitempty"`
	ErrorMessage    string `json:"errorMessage,omitempty"`
	ArtifactSHA256  string `json:"artifactSha256,omitempty"`
	ArtifactSize    int64  `json:"artifactSize,omitempty"`
	HasManifest     bool   `json:"hasManifest"`
	CancelRequested bool   `json:"cancelRequested"`
	RemoteState     string `json:"remoteState,omitempty"`
	RemoteObjectKey string `json:"-"`
	ArtifactPath    string `json:"-"`
	DestinationID   int64  `json:"-"`
	ScheduledAt     int64  `json:"scheduledAt"`
	StartedAt       *int64 `json:"startedAt,omitempty"`
	FinishedAt      *int64 `json:"finishedAt,omitempty"`

	// Phase 5/6 fields: detected platform, restore-verification state
	// machine and kit availability (phase-5 review P2-02: the jobs row is
	// the single authoritative verification status source, visible here).
	Platform        string `json:"-"`
	RecoveryKitPath string `json:"-"`

	VerifyStatus       string  `json:"verifyStatus,omitempty"`
	VerifyDetail       string  `json:"verifyDetail,omitempty"`
	VerifyTables       int64   `json:"verifyTables,omitempty"`
	VerifyRows         int64   `json:"verifyRows,omitempty"`
	VerifyDurationSecs float64 `json:"verifyDurationSecs,omitempty"`
	VerifyProfile      string  `json:"verifyProfile,omitempty"`
	HasVerifyReport    bool    `json:"hasVerifyReport"`
	HasRecoveryKit     bool    `json:"hasRecoveryKit"`

	ArchiveFormat    string `json:"archiveFormat,omitempty"`
	DumpJobs         int    `json:"dumpJobs,omitempty"`
	HasGlobals       bool   `json:"hasGlobals"`
	GlobalsPath      string `json:"-"`
	GlobalsSHA256    string `json:"-"`
	GlobalsSize      int64  `json:"-"`
	RemoteGlobalsKey string `json:"-"`
}

var ErrNotFound = errors.New("not found")

// scanTask reads the shared task column order.
func scanTask(scan func(dest ...any) error) (*Task, error) {
	var t Task
	var startedAt, finishedAt sql.NullInt64
	var errMsg, sha, cls string
	var size int64
	var hasManifestPath string
	var destinationID sql.NullInt64
	var remoteState, remoteKey string
	var verifyTables, verifyRows int64
	var verifyDur float64
	var hasVerifyReport bool
	if err := scan(&t.ID, &t.DatabaseID, &t.Status, &t.Attempt, &t.CancelRequested,
		&cls, &errMsg, &sha, &size, &hasManifestPath,
		&t.ScheduledAt, &startedAt, &finishedAt, &destinationID, &remoteState, &remoteKey,
		&t.Platform, &t.VerifyStatus, &t.VerifyDetail, &verifyTables, &verifyRows, &verifyDur,
		&t.VerifyProfile, &hasVerifyReport, &t.RecoveryKitPath,
		&t.ArchiveFormat, &t.DumpJobs, &t.GlobalsPath, &t.GlobalsSHA256, &t.GlobalsSize, &t.RemoteGlobalsKey); err != nil {
		return nil, err
	}
	if destinationID.Valid {
		t.DestinationID = destinationID.Int64
	}
	t.RemoteState = remoteState
	t.RemoteObjectKey = remoteKey
	t.ErrorClass = cls
	t.ErrorMessage = errMsg
	t.ArtifactSHA256 = sha
	t.ArtifactSize = size
	t.HasManifest = hasManifestPath != ""
	// Kit availability claims the FILE exists, not just that a path is
	// recorded (round-2 P2-02: a stale reference must not advertise a
	// download that 404s).
	t.HasRecoveryKit = t.RecoveryKitPath != "" && regularFileExists(t.RecoveryKitPath)
	t.HasGlobals = (t.GlobalsPath != "" && regularFileExists(t.GlobalsPath)) ||
		(t.RemoteState == "committed" && t.RemoteGlobalsKey != "")
	if t.ArchiveFormat == "" {
		t.ArchiveFormat = "custom"
	}
	if t.DumpJobs <= 0 {
		t.DumpJobs = 1
	}
	t.VerifyTables = verifyTables
	t.VerifyRows = verifyRows
	t.VerifyDurationSecs = verifyDur
	t.HasVerifyReport = hasVerifyReport
	if startedAt.Valid {
		v := startedAt.Int64
		t.StartedAt = &v
	}
	if finishedAt.Valid {
		v := finishedAt.Int64
		t.FinishedAt = &v
	}
	return &t, nil
}

const taskColumns = `id, database_id, status, attempt, cancel_requested,
	error_class, error_message, artifact_sha256, artifact_size, manifest_path,
	scheduled_at, started_at, finished_at, destination_id, remote_state, remote_object_key,
	COALESCE(platform,''), COALESCE(verify_status,''), COALESCE(verify_detail,''),
	verify_tables, verify_rows, verify_duration_secs, COALESCE(verify_profile,''),
	(verify_report != ''), COALESCE(recovery_kit_path,''),
	COALESCE(archive_format,'custom'), COALESCE(dump_jobs,1),
	COALESCE(globals_path,''), COALESCE(globals_sha256,''), COALESCE(globals_size,0),
	COALESCE(remote_globals_key,'')`

// GetTask loads one job.
func GetTask(dbh *sql.DB, id int64) (*Task, error) {
	t, err := scanTask(func(dest ...any) error {
		return dbh.QueryRow(`SELECT `+taskColumns+` FROM jobs WHERE id = ?`, id).Scan(dest...)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// ListTasks returns the newest jobs, optionally filtered by database.
func ListTasks(dbh *sql.DB, databaseID int64, limit int) ([]*Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + taskColumns + ` FROM jobs`
	args := []any{}
	if databaseID > 0 {
		q += ` WHERE database_id = ?`
		args = append(args, databaseID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := dbh.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Database is the API-safe view (never exposes encrypted credentials).
type Database struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Platform      string `json:"platform"`
	EnvTag        string `json:"envTag"`
	ServerVersion string `json:"serverVersion"`
	SSLMode       string `json:"sslMode"`                 // persisted TLS choice; visible status (round-1 P1-09)
	DestinationID *int64 `json:"destinationId,omitempty"` // nil: local-only backups
	LastTask      *Task  `json:"lastTask,omitempty"`
	CreatedAt     int64  `json:"createdAt"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// GetDatabase loads one database plus its latest job.
func GetDatabase(dbh *sql.DB, id int64) (*Database, error) {
	d := &Database{}
	var destID sql.NullInt64
	err := dbh.QueryRow(`SELECT id, name, platform, env_tag, server_version, sslmode, destination_id, created_at, updated_at
		FROM databases WHERE id = ? AND deleted_at IS NULL`, id).
		Scan(&d.ID, &d.Name, &d.Platform, &d.EnvTag, &d.ServerVersion, &d.SSLMode, &destID, &d.CreatedAt, &d.UpdatedAt)
	if destID.Valid {
		d.DestinationID = &destID.Int64
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	lt, err := latestTask(dbh, id)
	if err == nil {
		d.LastTask = lt
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return d, nil
}

// ListDatabases returns all registrations, newest job attached.
func ListDatabases(dbh *sql.DB) ([]*Database, error) {
	rows, err := dbh.Query(`SELECT id, name, platform, env_tag, server_version, sslmode, destination_id, created_at, updated_at
		FROM databases WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Database
	for rows.Next() {
		d := &Database{}
		var destID sql.NullInt64
		if err := rows.Scan(&d.ID, &d.Name, &d.Platform, &d.EnvTag, &d.ServerVersion, &d.SSLMode, &destID, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, err
		}
		if destID.Valid {
			d.DestinationID = &destID.Int64
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, d := range out {
		if lt, err := latestTask(dbh, d.ID); err == nil {
			d.LastTask = lt
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	return out, nil
}

func latestTask(dbh *sql.DB, databaseID int64) (*Task, error) {
	t, err := scanTask(func(dest ...any) error {
		return dbh.QueryRow(`SELECT `+taskColumns+` FROM jobs WHERE database_id = ?
			ORDER BY id DESC LIMIT 1`, databaseID).Scan(dest...)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// GetTaskVerifyReport loads the structured deep-verification report JSON for
// one job. Returns ErrNotFound when the job does not exist or has no report.
func GetTaskVerifyReport(dbh *sql.DB, jobID int64) (*verifier.VerifyReport, error) {
	var raw string
	err := dbh.QueryRow(`SELECT COALESCE(verify_report,'') FROM jobs WHERE id = ?`, jobID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && raw == "") {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var rep verifier.VerifyReport
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		return nil, err
	}
	return &rep, nil
}

// GetDatabaseVerifyChecks loads the configured custom read-only verification
// SQL checks for an active database.
func GetDatabaseVerifyChecks(dbh *sql.DB, dbID int64) ([]verifier.SQLCheck, error) {
	var raw string
	err := dbh.QueryRow(`SELECT COALESCE(verify_checks_json,'[]') FROM databases WHERE id = ? AND deleted_at IS NULL`, dbID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return []verifier.SQLCheck{}, nil
	}
	var checks []verifier.SQLCheck
	if err := json.Unmarshal([]byte(raw), &checks); err != nil {
		return nil, err
	}
	if checks == nil {
		checks = []verifier.SQLCheck{}
	}
	return checks, nil
}

// SetDatabaseVerifyChecks validates and atomically replaces a database's custom
// read-only verification SQL checks.
func SetDatabaseVerifyChecks(dbh *sql.DB, dbID int64, checks []verifier.SQLCheck) ([]verifier.SQLCheck, error) {
	clean, err := verifier.NormalizeAndValidateSQLChecks(checks)
	if err != nil {
		return nil, err
	}
	if clean == nil {
		clean = []verifier.SQLCheck{}
	}
	b, err := json.Marshal(clean)
	if err != nil {
		return nil, err
	}
	res, err := dbh.Exec(`
		UPDATE databases SET verify_checks_json = ?, updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL`, string(b), dbID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return clean, nil
}
