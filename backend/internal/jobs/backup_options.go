package jobs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	MaxFilterSchemas          = 50
	MaxFilterExcludeTableData = 100
	MinParallelJobs           = 1
	MaxParallelJobs           = 8
)

var (
	// Strictly lowercase unquoted PostgreSQL identifiers to avoid pg_dump
	// identifier case-folding ambiguity (Pi Review P1-8).
	pgLowerIdentRe   = regexp.MustCompile(`^[a-z_][a-z0-9_$]{0,62}$`)
	pgLowerRelPairRe = regexp.MustCompile(`^([a-z_][a-z0-9_$]{0,62})\.([a-z_][a-z0-9_$]{0,62})$`)
)

// BackupOptions configures per-database dump filtering, companion globals
// export, and parallel dump/restore concurrency.
type BackupOptions struct {
	IncludeSchemas   []string `json:"includeSchemas"`
	ExcludeSchemas   []string `json:"excludeSchemas"`
	ExcludeTableData []string `json:"excludeTableData"`
	IncludeGlobals   bool     `json:"includeGlobals"`
	DumpJobs         int      `json:"dumpJobs"`
	RestoreJobs      int      `json:"restoreJobs"`
}

// DefaultBackupOptions returns the safe default options for every database.
func DefaultBackupOptions() BackupOptions {
	return BackupOptions{
		IncludeSchemas:   []string{},
		ExcludeSchemas:   []string{},
		ExcludeTableData: []string{},
		IncludeGlobals:   false,
		DumpJobs:         1,
		RestoreJobs:      1,
	}
}

// HasSchemaFilters reports whether schema-level filtering is configured.
func (o BackupOptions) HasSchemaFilters() bool {
	return len(o.IncludeSchemas) > 0 || len(o.ExcludeSchemas) > 0
}

// isForbiddenFilterSchema rejects PostgreSQL system schemas and TimescaleDB
// internal catalog schemas whose partial selection/exclusion breaks restores.
func isForbiddenFilterSchema(s string) bool {
	switch s {
	case "pg_catalog", "information_schema", "pg_toast", "pg_temp":
		return true
	}
	return strings.HasPrefix(s, "pg_toast_") ||
		strings.HasPrefix(s, "pg_temp_") ||
		strings.HasPrefix(s, "_timescaledb_")
}

// Validate normalizes (trims, deduplicates while preserving order, defaults
// jobs to 1 when 0) and strictly validates BackupOptions.
func (o *BackupOptions) Validate() error {
	if o == nil {
		return errors.New("backup options cannot be nil")
	}
	if o.DumpJobs == 0 {
		o.DumpJobs = 1
	}
	if o.RestoreJobs == 0 {
		o.RestoreJobs = 1
	}
	if o.DumpJobs < MinParallelJobs || o.DumpJobs > MaxParallelJobs {
		return fmt.Errorf("dumpJobs must be between %d and %d", MinParallelJobs, MaxParallelJobs)
	}
	if o.RestoreJobs < MinParallelJobs || o.RestoreJobs > MaxParallelJobs {
		return fmt.Errorf("restoreJobs must be between %d and %d", MinParallelJobs, MaxParallelJobs)
	}

	inc, err := validateSchemaList("includeSchemas", o.IncludeSchemas)
	if err != nil {
		return err
	}
	exc, err := validateSchemaList("excludeSchemas", o.ExcludeSchemas)
	if err != nil {
		return err
	}
	for _, s := range inc {
		if slices.Contains(exc, s) {
			return fmt.Errorf("schema %q cannot appear in both includeSchemas and excludeSchemas", s)
		}
	}

	excData, err := validateTableDataList(o.ExcludeTableData)
	if err != nil {
		return err
	}

	o.IncludeSchemas = inc
	o.ExcludeSchemas = exc
	o.ExcludeTableData = excData
	return nil
}

func validateSchemaList(field string, raw []string) ([]string, error) {
	if len(raw) > MaxFilterSchemas {
		return nil, fmt.Errorf("%s supports at most %d schemas", field, MaxFilterSchemas)
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if !pgLowerIdentRe.MatchString(s) {
			return nil, fmt.Errorf("%s contains invalid schema %q: must be lowercase PostgreSQL identifier (^[a-z_][a-z0-9_$]*$)", field, s)
		}
		if isForbiddenFilterSchema(s) {
			return nil, fmt.Errorf("%s cannot reference system/internal schema %q", field, s)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out, nil
}

func validateTableDataList(raw []string) ([]string, error) {
	if len(raw) > MaxFilterExcludeTableData {
		return nil, fmt.Errorf("excludeTableData supports at most %d tables", MaxFilterExcludeTableData)
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		m := pgLowerRelPairRe.FindStringSubmatch(s)
		if m == nil {
			return nil, fmt.Errorf("excludeTableData contains invalid table %q: must be lowercase schema.table", s)
		}
		if isForbiddenFilterSchema(m[1]) {
			return nil, fmt.Errorf("excludeTableData cannot reference system/internal schema %q", m[1])
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out, nil
}

// GetDatabaseBackupOptions loads the persisted backup options for a live database.
func GetDatabaseBackupOptions(dbh *sql.DB, dbID int64) (BackupOptions, error) {
	var rawInc, rawExc, rawExcData string
	var incGlobals int
	var dumpJobs, restoreJobs int
	err := dbh.QueryRow(`
		SELECT dump_schemas, dump_exclude_schemas, dump_exclude_table_data,
		       dump_include_globals, dump_jobs, restore_jobs
		FROM databases WHERE id = ? AND deleted_at IS NULL`, dbID).Scan(
		&rawInc, &rawExc, &rawExcData, &incGlobals, &dumpJobs, &restoreJobs)
	if err != nil {
		return BackupOptions{}, err
	}
	opts := DefaultBackupOptions()
	if err := json.Unmarshal([]byte(rawInc), &opts.IncludeSchemas); err != nil {
		return BackupOptions{}, fmt.Errorf("stored dump_schemas is corrupt JSON: %w", err)
	}
	if err := json.Unmarshal([]byte(rawExc), &opts.ExcludeSchemas); err != nil {
		return BackupOptions{}, fmt.Errorf("stored dump_exclude_schemas is corrupt JSON: %w", err)
	}
	if err := json.Unmarshal([]byte(rawExcData), &opts.ExcludeTableData); err != nil {
		return BackupOptions{}, fmt.Errorf("stored dump_exclude_table_data is corrupt JSON: %w", err)
	}
	opts.IncludeGlobals = incGlobals != 0
	opts.DumpJobs = dumpJobs
	opts.RestoreJobs = restoreJobs
	if err := opts.Validate(); err != nil {
		return BackupOptions{}, fmt.Errorf("stored backup options invalid: %w", err)
	}
	return opts, nil
}

// SetDatabaseBackupOptions validates and persists backup options for a live database.
func SetDatabaseBackupOptions(dbh *sql.DB, dbID int64, opts BackupOptions) (BackupOptions, error) {
	if err := opts.Validate(); err != nil {
		return BackupOptions{}, err
	}
	incJSON, err := json.Marshal(opts.IncludeSchemas)
	if err != nil {
		return BackupOptions{}, err
	}
	excJSON, err := json.Marshal(opts.ExcludeSchemas)
	if err != nil {
		return BackupOptions{}, err
	}
	excDataJSON, err := json.Marshal(opts.ExcludeTableData)
	if err != nil {
		return BackupOptions{}, err
	}
	incGlobalsInt := 0
	if opts.IncludeGlobals {
		incGlobalsInt = 1
	}
	res, err := dbh.Exec(`
		UPDATE databases
		SET dump_schemas = ?, dump_exclude_schemas = ?, dump_exclude_table_data = ?,
		    dump_include_globals = ?, dump_jobs = ?, restore_jobs = ?,
		    updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL`,
		string(incJSON), string(excJSON), string(excDataJSON),
		incGlobalsInt, opts.DumpJobs, opts.RestoreJobs, dbID)
	if err != nil {
		return BackupOptions{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return BackupOptions{}, sql.ErrNoRows
	}
	return opts, nil
}
