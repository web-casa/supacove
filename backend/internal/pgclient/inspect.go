package pgclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// TestResult carries what the kernel needs from a successful connection test.
type TestResult struct {
	ServerVersion string
	ServerMajor   int
}

// Test connects with pgx and reports the server version. The pgx
// configuration is built from the SAME ConnInfo the dumper uses, so both
// paths share host/user/db/TLS semantics by construction.
func Test(ctx context.Context, c *ConnInfo) (*TestResult, error) {
	cfg, err := pgxConfig(c)
	if err != nil {
		return nil, err
	}
	conn, err := pgxConnect(ctx, cfg)
	if err != nil {
		return nil, ClassifyError(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var version string
	if err := conn.QueryRow(ctx, `SELECT version()`).Scan(&version); err != nil {
		return nil, ClassifyError(err)
	}
	major, err := ServerMajor(version)
	if err != nil {
		return nil, err
	}
	return &TestResult{ServerVersion: version, ServerMajor: major}, nil
}

// FilterOptions configures optional schema and table-data filtering during
// backup pre-flight inspection. All identifiers are assumed pre-validated as
// lowercase unquoted PostgreSQL names.
type FilterOptions struct {
	IncludeSchemas   []string
	ExcludeSchemas   []string
	ExcludeTableData []string
}

// HasSchemaFilters reports whether schema inclusion or exclusion is active.
func (f FilterOptions) HasSchemaFilters() bool {
	return len(f.IncludeSchemas) > 0 || len(f.ExcludeSchemas) > 0
}

// IsSuperuser probes whether the connected PostgreSQL role has SUPERUSER
// privilege (used to decide whether pg_dumpall --globals-only can export role
// password hashes or must pass --no-role-passwords).
func IsSuperuser(ctx context.Context, c *ConnInfo) (bool, error) {
	cfg, err := pgxConfig(c)
	if err != nil {
		return false, err
	}
	conn, err := pgxConnect(ctx, cfg)
	if err != nil {
		return false, ClassifyError(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var super bool
	if err := conn.QueryRow(ctx, `SELECT COALESCE(rolsuper, false) FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		return false, ClassifyError(err)
	}
	return super, nil
}

// query covers relationship owners, routine owners, schema owners, ACL
// grantees and default-ACL references — a fresh cluster needs all of these
// roles to exist before pg_restore (round-1 review P1-10).
type Extension struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// MaxManifestTables caps how many per-table metadata entries are stored in the
// backup manifest so multi-tenant databases with tens of thousands of tables do
// not bloat manifest.json. TableCount always holds the full count.
const MaxManifestTables = 5000

// TableStat records catalog-only per-table metadata collected at backup time
// (zero full-table scan on production). EstRows comes from pg_class.reltuples
// (-1 if never analyzed) and LiveTuples comes from pg_stat_all_tables.n_live_tup
// (-1 if unavailable).
type TableStat struct {
	Schema      string `json:"schema"`
	Name        string `json:"name"`
	RelKind     string `json:"relKind"`               // "r" (ordinary/leaf) or "p" (partitioned parent)
	IsPartition bool   `json:"isPartition,omitempty"` // true for leaf partitions
	EstRows     int64  `json:"estRows"`               // pg_class.reltuples (-1 = unanalyzed)
	LiveTuples  int64  `json:"liveTuples"`            // pg_stat_all_tables.n_live_tup (-1 = unknown)
	SizeBytes   int64  `json:"sizeBytes"`             // pg_relation_size (0 for partitioned parent)
}

type Dependencies struct {
	Extensions       []Extension `json:"extensions"`
	Roles            []string    `json:"roles"`
	HasLargeObjects  bool        `json:"hasLargeObjects"`
	HasForeignTables bool        `json:"hasForeignTables"`
	ServerEncoding   string      `json:"serverEncoding"`
	// TableCount is the number of user tables at dump time (after applying any
	// configured schema filters). It is the expected-object-set baseline restore
	// verification compares against (phase-5 review P1-08): a restore that
	// completes without error but loses tables must NOT be reported as verified.
	TableCount int64 `json:"tableCount"`
	// UnfilteredTableCount records the total user-table count before schema
	// filtering (equals TableCount when no schema filters are active).
	UnfilteredTableCount int64 `json:"unfilteredTableCount,omitempty"`
	// TableStats holds catalog-only per-table baselines (non-system, non-extension
	// tables of relkind 'r'/'p'), capped at MaxManifestTables. Collected before
	// pg_dump starts (not in the pg_dump MVCC snapshot).
	TableStats          []TableStat `json:"tableStats,omitempty"`
	TableStatsTruncated bool        `json:"tableStatsTruncated,omitempty"`
	// SourceDBBytes is the physical size of the source database
	// (pg_database_size) at collection time — the first of the three volume
	// metrics (dev-plan §0; measured口径: reported by the server, NOT
	// derived from the archive). 0 = unknown.
	SourceDBBytes int64 `json:"sourceDBBytes"`
	// StandardConformingStrings records `SHOW standard_conforming_strings`
	// ("on" / "off") at dump time. PostgreSQL 19 permanently forces this GUC
	// to "on", so pre-19 dumps with "off" require pg_dump >= 19 or a target
	// compatibility check.
	StandardConformingStrings string `json:"standardConformingStrings,omitempty"`
	// DefaultToastCompression records `SHOW default_toast_compression`
	// (e.g. "pglz" / "lz4") at dump time when supported by the server.
	DefaultToastCompression string `json:"defaultToastCompression,omitempty"`
}

// CollectDependencies gathers the restore-relevant facts recorded in the
// manifest (dev-plan P2 task 6, protocol E).
func CollectDependencies(ctx context.Context, c *ConnInfo) (*Dependencies, error) {
	return CollectDependenciesWithFilter(ctx, c, FilterOptions{})
}

// CollectDependenciesWithFilter gathers restore-relevant facts and enforces
// fail-closed pre-dump assertions for configured schema/table-data filters:
//   - Every includeSchemas / excludeSchemas entry must exist (to_regnamespace).
//   - Every excludeTableData entry must exist and must NOT be a partitioned
//     parent (relkind='p'), because pg_dump --exclude-table-data does not
//     cascade to child partitions (Pi Review P1-7).
//   - When includeSchemas is set, objects in those schemas must not depend on
//     extensions installed in excluded non-system schemas (Pi Review P1-6).
//   - If schema filters match 0 tables in a non-empty database, fail closed so
//     a typo can never produce a "verified empty backup" (Pi Review P0-2).
func CollectDependenciesWithFilter(ctx context.Context, c *ConnInfo, filter FilterOptions) (*Dependencies, error) {
	cfg, err := pgxConfig(c)
	if err != nil {
		return nil, err
	}
	conn, err := pgxConnect(ctx, cfg)
	if err != nil {
		return nil, ClassifyError(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	// Pre-flight filter assertions (fail-closed before pg_dump starts).
	for _, s := range filter.IncludeSchemas {
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT to_regnamespace($1) IS NOT NULL`, s).Scan(&exists); err != nil {
			return nil, ClassifyError(err)
		}
		if !exists {
			return nil, &Classified{Class: ClassUnknown,
				Err: fmt.Errorf("includeSchemas: schema %q does not exist in database %q", s, c.DBName)}
		}
	}
	for _, s := range filter.ExcludeSchemas {
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT to_regnamespace($1) IS NOT NULL`, s).Scan(&exists); err != nil {
			return nil, ClassifyError(err)
		}
		if !exists {
			return nil, &Classified{Class: ClassUnknown,
				Err: fmt.Errorf("excludeSchemas: schema %q does not exist in database %q", s, c.DBName)}
		}
	}
	for _, rel := range filter.ExcludeTableData {
		dot := strings.IndexByte(rel, '.')
		if dot <= 0 || dot >= len(rel)-1 {
			return nil, &Classified{Class: ClassUnknown,
				Err: fmt.Errorf("excludeTableData: invalid schema.table %q", rel)}
		}
		sch, tbl := rel[:dot], rel[dot+1:]
		var relkind string
		err := conn.QueryRow(ctx, `
			SELECT c.relkind::text
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, sch, tbl).Scan(&relkind)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &Classified{Class: ClassUnknown,
				Err: fmt.Errorf("excludeTableData: table %q does not exist in database %q", rel, c.DBName)}
		}
		if err != nil {
			return nil, ClassifyError(err)
		}
		if relkind == "p" {
			return nil, &Classified{Class: ClassUnknown,
				Err: fmt.Errorf("excludeTableData: %q is a partitioned parent table (relkind='p'); pg_dump --exclude-table-data does not cascade to child partitions — specify concrete leaf partition tables or use excludeSchemas instead", rel)}
		}
	}
	if len(filter.IncludeSchemas) > 0 {
		depRows, derr := conn.Query(ctx, `
			SELECT DISTINCT extn.nspname, e.extname
			FROM pg_depend d
			JOIN pg_depend ed
			  ON ed.classid = d.refclassid
			 AND ed.objid = d.refobjid
			 AND ed.deptype = 'e'
			 AND ed.refclassid = 'pg_extension'::regclass
			JOIN pg_extension e ON e.oid = ed.refobjid
			JOIN pg_namespace extn ON extn.oid = e.extnamespace
			WHERE extn.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND NOT (extn.nspname = ANY($1::text[]))
			  AND (
			    (d.classid = 'pg_class'::regclass AND d.objid IN (
			      SELECT c.oid FROM pg_class c
			      JOIN pg_namespace n ON n.oid = c.relnamespace
			      WHERE n.nspname = ANY($1::text[])
			    ))
			    OR (d.classid = 'pg_proc'::regclass AND d.objid IN (
			      SELECT p.oid FROM pg_proc p
			      JOIN pg_namespace n ON n.oid = p.pronamespace
			      WHERE n.nspname = ANY($1::text[])
			    ))
			    OR (d.classid = 'pg_type'::regclass AND d.objid IN (
			      SELECT t.oid FROM pg_type t
			      JOIN pg_namespace n ON n.oid = t.typnamespace
			      WHERE n.nspname = ANY($1::text[])
			    ))
			    OR (d.classid = 'pg_rewrite'::regclass AND d.objid IN (
			      SELECT rw.oid FROM pg_rewrite rw
			      JOIN pg_class c ON c.oid = rw.ev_class
			      JOIN pg_namespace n ON n.oid = c.relnamespace
			      WHERE n.nspname = ANY($1::text[])
			    ))
			  )
			ORDER BY 1, 2`, filter.IncludeSchemas)
		if derr != nil {
			return nil, ClassifyError(derr)
		}
		var missing []string
		for depRows.Next() {
			var extSchema, extName string
			if serr := depRows.Scan(&extSchema, &extName); serr != nil {
				depRows.Close()
				return nil, ClassifyError(serr)
			}
			missing = append(missing, fmt.Sprintf("%s (schema %q)", extName, extSchema))
		}
		depRows.Close()
		if err := depRows.Err(); err != nil {
			return nil, ClassifyError(err)
		}
		if len(missing) > 0 {
			return nil, &Classified{Class: ClassUnknown,
				Err: fmt.Errorf("includeSchemas omits extension schemas required by included objects: %s — add those schemas to includeSchemas so restores do not fail", strings.Join(missing, ", "))}
		}
	}

	d := &Dependencies{}

	if err := conn.QueryRow(ctx,
		`SELECT pg_encoding_to_char(encoding) FROM pg_database WHERE datname = current_database()`).
		Scan(&d.ServerEncoding); err != nil {
		return nil, ClassifyError(err)
	}

	var rows pgx.Rows
	if filter.HasSchemaFilters() {
		// pg_dump --schema / --exclude-schema only includes CREATE EXTENSION
		// for extensions installed in selected schemas (plus built-in plpgsql
		// in pg_catalog which is always present on target clusters). Filtering
		// manifest extensions avoids failing restore verification over
		// extensions belonging to excluded schemas (Codex P1-2).
		rows, err = conn.Query(ctx, `
			SELECT e.extname, COALESCE(e.extversion,'')
			FROM pg_extension e
			JOIN pg_namespace n ON n.oid = e.extnamespace
			WHERE n.nspname = 'pg_catalog'
			   OR (
			     (cardinality($1::text[]) = 0 OR n.nspname = ANY($1::text[]))
			     AND (cardinality($2::text[]) = 0 OR NOT (n.nspname = ANY($2::text[])))
			   )
			ORDER BY 1`,
			nonNilSlice(filter.IncludeSchemas), nonNilSlice(filter.ExcludeSchemas))
	} else {
		rows, err = conn.Query(ctx,
			`SELECT extname, COALESCE(extversion,'') FROM pg_extension ORDER BY 1`)
	}
	if err != nil {
		return nil, ClassifyError(err)
	}
	for rows.Next() {
		var name, ver string
		if err := rows.Scan(&name, &ver); err != nil {
			rows.Close()
			return nil, ClassifyError(err)
		}
		d.Extensions = append(d.Extensions, Extension{Name: name, Version: ver})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, ClassifyError(err)
	}

	if err := conn.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_largeobject_metadata)`).Scan(&d.HasLargeObjects); err != nil {
		return nil, ClassifyError(err)
	}
	if err := conn.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_foreign_table)`).Scan(&d.HasForeignTables); err != nil {
		return nil, ClassifyError(err)
	}
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM pg_tables
		 WHERE schemaname NOT IN (`+ExcludedInternalSchemasSQL+`)`).
		Scan(&d.UnfilteredTableCount); err != nil {
		return nil, ClassifyError(err)
	}
	if filter.HasSchemaFilters() {
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM pg_tables
			 WHERE schemaname NOT IN (`+ExcludedInternalSchemasSQL+`)
			   AND (cardinality($1::text[]) = 0 OR schemaname = ANY($1::text[]))
			   AND (cardinality($2::text[]) = 0 OR NOT (schemaname = ANY($2::text[])))`,
			nonNilSlice(filter.IncludeSchemas), nonNilSlice(filter.ExcludeSchemas)).
			Scan(&d.TableCount); err != nil {
			return nil, ClassifyError(err)
		}
		if d.TableCount == 0 && d.UnfilteredTableCount > 0 {
			return nil, &Classified{Class: ClassUnknown,
				Err: fmt.Errorf("schema filter matched 0 of %d user tables; refusing to create an empty backup", d.UnfilteredTableCount)}
		}
	} else {
		d.TableCount = d.UnfilteredTableCount
	}
	// Physical size of the source database (best effort: a permission error
	// here must not fail the backup; 0 = unknown).
	_ = conn.QueryRow(ctx, `SELECT pg_database_size(current_database())`).
		Scan(&d.SourceDBBytes)
	// PG 19 compatibility & compression metadata (best effort, read-only).
	_ = conn.QueryRow(ctx, `SHOW standard_conforming_strings`).
		Scan(&d.StandardConformingStrings)
	_ = conn.QueryRow(ctx, `SHOW default_toast_compression`).
		Scan(&d.DefaultToastCompression)

	// Catalog-only per-table metadata (best effort, zero full-table scan).
	// Excludes system schemas and extension-owned member tables so the list
	// aligns with user objects dumped into the archive TOC.
	if tsRows, terr := conn.Query(ctx, `
		SELECT n.nspname,
		       c.relname,
		       c.relkind::text,
		       c.relispartition,
		       CASE WHEN c.reltuples < 0 THEN -1::bigint ELSE c.reltuples::bigint END,
		       COALESCE(st.n_live_tup, -1)::bigint,
		       CASE WHEN c.relkind = 'r' THEN COALESCE(pg_relation_size(c.oid), 0)::bigint ELSE 0::bigint END
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_stat_all_tables st ON st.relid = c.oid
		WHERE n.nspname NOT IN (`+ExcludedInternalSchemasSQL+`)
		  AND n.nspname NOT LIKE 'pg_temp_%'
		  AND n.nspname NOT LIKE 'pg_toast_temp_%'
		  AND (cardinality($2::text[]) = 0 OR n.nspname = ANY($2::text[]))
		  AND (cardinality($3::text[]) = 0 OR NOT (n.nspname = ANY($3::text[])))
		  AND c.relkind IN ('r','p')
		  AND NOT EXISTS (
		      SELECT 1 FROM pg_depend dep
		      WHERE dep.classid = 'pg_class'::regclass
		        AND dep.objid = c.oid
		        AND dep.deptype = 'e'
		  )
		ORDER BY COALESCE(st.n_live_tup, -1) DESC, c.reltuples DESC, n.nspname ASC, c.relname ASC
		LIMIT $1`, MaxManifestTables+1, nonNilSlice(filter.IncludeSchemas), nonNilSlice(filter.ExcludeSchemas)); terr == nil {
		for tsRows.Next() {
			var ts TableStat
			if err := tsRows.Scan(&ts.Schema, &ts.Name, &ts.RelKind, &ts.IsPartition, &ts.EstRows, &ts.LiveTuples, &ts.SizeBytes); err != nil {
				break
			}
			if len(d.TableStats) >= MaxManifestTables {
				d.TableStatsTruncated = true
				break
			}
			d.TableStats = append(d.TableStats, ts)
		}
		tsRows.Close()
	}

	// Shared dependency roles: relation/routine/schema owners, table/schema/
	// routine/sequence/type/default-ACL grantees, and RLS policy roles.
	// pg_shdepend is the authoritative PostgreSQL role-reference catalog; keep
	// the legacy catalog UNION alongside it so restricted environments never
	// regress.
	rows, err = conn.Query(ctx, `
		SELECT DISTINCT rolname FROM (
		    SELECT r.rolname AS rolname
		    FROM pg_shdepend sd
		    JOIN pg_roles r ON r.oid = sd.refobjid
		    WHERE sd.refclassid = 'pg_authid'::regclass
		      AND sd.dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
		    UNION
		    SELECT r.rolname AS rolname
		    FROM pg_class c JOIN pg_roles r ON r.oid = c.relowner
		                     JOIN pg_namespace n ON n.oid = c.relnamespace
		    WHERE n.nspname NOT IN ('pg_catalog','information_schema','pg_toast')
		    UNION
		    SELECT r.rolname
		    FROM pg_proc p JOIN pg_roles r ON r.oid = p.proowner
		                   JOIN pg_namespace n ON n.oid = p.pronamespace
		    WHERE n.nspname NOT IN ('pg_catalog','information_schema','pg_toast')
		    UNION
		    SELECT r.rolname
		    FROM pg_namespace ns JOIN pg_roles r ON r.oid = ns.nspowner
		    WHERE ns.nspname NOT IN ('pg_catalog','information_schema','pg_toast')
		    UNION
		    SELECT grantee::text
		    FROM information_schema.role_table_grants
		    WHERE table_schema NOT IN ('pg_catalog','information_schema')
		      AND grantee NOT IN ('PUBLIC','postgres')
		    UNION
		    SELECT r.rolname
		    FROM pg_default_acl d, pg_roles r
		    WHERE r.oid = d.defaclrole
		) u WHERE rolname IS NOT NULL ORDER BY 1`)
	if err != nil {
		return nil, ClassifyError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, ClassifyError(err)
		}
		d.Roles = append(d.Roles, name)
	}
	if err := rows.Err(); err != nil {
		return nil, ClassifyError(err)
	}
	return d, nil
}

// SanitizeMessage is the shared credential scrubber for stored error text:
// URI schemes+userinfo are rewritten, then every `password = value`
// occurrence has its VALUE replaced — quoted values in full, bare values up
// to the next delimiter (phase-8 canary: the old replacer kept the secret
// body). Idempotent.
//
// COMPOSITION ORDER (round-2 review): callers MUST run redact.Secrets
// (whole-known-secret removal) BEFORE this function. The reverse order
// truncates the secret body, so a later whole-secret match no longer finds
// it — the constraint is enforced by convention and tested, not by magic.
func SanitizeMessage(msg string) string {
	msg = redactAgeSecretKeys(msg)
	msg = redactURIUserinfo(msg)
	return redactKeywordValues(msg)
}

// redactAgeSecretKeys scrubs any age private key token (both classic
// AGE-SECRET-KEY-1… and post-quantum hybrid AGE-SECRET-KEY-PQ-1…) regardless
// of whether the caller explicitly supplied it via redact.Secrets. Idempotent.
func redactAgeSecretKeys(msg string) string {
	const prefix = "age-secret-key-"
	const marker = "[REDACTED]"
	lower := asciiLower(msg)
	if !strings.Contains(lower, prefix) {
		return msg
	}
	var out strings.Builder
	i := 0
	for i < len(msg) {
		j := strings.Index(lower[i:], prefix)
		if j < 0 {
			out.WriteString(msg[i:])
			return out.String()
		}
		abs := i + j
		out.WriteString(msg[i:abs])
		out.WriteString(marker)
		e := abs + len(prefix)
		for e < len(msg) {
			c := msg[e]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
				e++
				continue
			}
			break
		}
		i = e
	}
	return out.String()
}

// asciiLower folds A-Z only — byte-for-byte length-preserving, unlike
// strings.ToLower (whose Unicode folding, e.g. İ, shifts byte offsets and
// made index arithmetic on the original string wrong — round-2 review).
func asciiLower(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// redactURIUserinfo rewrites postgres URIs, dropping the entire authority
// userinfo: postgresql://user:secret@host/db → postgres-uri://[REDACTED]/db.
// (The old scheme-prefix replacer kept user:secret — a round-1 review note.)
func redactURIUserinfo(msg string) string {
	lower := asciiLower(msg)
	var out strings.Builder
	i := 0
	for i < len(msg) {
		idx := strings.Index(lower[i:], "postgres")
		if idx < 0 {
			out.WriteString(msg[i:])
			return out.String()
		}
		abs := i + idx
		rest := lower[abs:]
		if strings.HasPrefix(rest, "postgresql://") || strings.HasPrefix(rest, "postgres://") {
			schemeLen := len("postgres://")
			if strings.HasPrefix(rest, "postgresql://") {
				schemeLen = len("postgresql://")
			}
			out.WriteString(msg[i:abs])
			out.WriteString("postgres-uri://[REDACTED]")
			// Skip the authority: if an '@' appears before the next
			// whitespace, advance past the last '@' first so an unencoded '/'
			// inside a password cannot prematurely terminate userinfo
			// redaction, then skip through the next '/', whitespace, or end.
			authStart := abs + schemeLen
			wsEnd := authStart
			for wsEnd < len(msg) && msg[wsEnd] != ' ' && msg[wsEnd] != '\t' && msg[wsEnd] != '\n' && msg[wsEnd] != '\r' {
				wsEnd++
			}
			e := authStart
			if at := strings.LastIndexByte(msg[authStart:wsEnd], '@'); at >= 0 {
				e = authStart + at + 1
			}
			for e < wsEnd && msg[e] != '/' {
				e++
			}
			i = e // keep the path (dbname)
			continue
		}
		out.WriteString(msg[i : abs+len("postgres")])
		i = abs + len("postgres")
	}
	return out.String()
}

// redactKeywordValues single-pass scanner: finds each case-insensitive
// `password` keyword followed by optional whitespace, '=', optional
// whitespace, then redacts the value (quoted → through the closing quote
// with escapes; bare → to the next delimiter).
func redactKeywordValues(msg string) string {
	const marker = "[REDACTED]"
	lower := asciiLower(msg)
	var out strings.Builder
	i := 0
	writeTailFrom := func(from int) { out.WriteString(msg[from:]) }
	for i < len(msg) {
		j := strings.Index(lower[i:], "password")
		if j < 0 {
			writeTailFrom(i)
			return out.String()
		}
		abs := i + j
		// Must be the whole keyword (not part of e.g. "spassword").
		if abs > 0 && isKeywordChar(lower[abs-1]) {
			out.WriteString(msg[i : abs+len("password")])
			i = abs + len("password")
			continue
		}
		k := abs + len("password")
		m := k
		for m < len(msg) && (msg[m] == ' ' || msg[m] == '\t') {
			m++
		}
		if m >= len(msg) || msg[m] != '=' {
			// Not an assignment; keep scanning after the keyword.
			out.WriteString(msg[i:m])
			i = m
			continue
		}
		m++ // past '='
		for m < len(msg) && (msg[m] == ' ' || msg[m] == '\t') {
			m++
		}
		// Copy through the '=' and padding.
		out.WriteString(msg[i:m])
		if strings.HasPrefix(msg[m:], marker) {
			out.WriteString(marker) // already redacted: idempotent
			i = m + len(marker)
			continue
		}
		if m < len(msg) && (msg[m] == '\'' || msg[m] == '"') {
			q := msg[m]
			e := m + 1
			for e < len(msg) {
				if msg[e] == '\\' {
					e += 2
					continue
				}
				if msg[e] == q {
					break
				}
				e++
			}
			if e >= len(msg) {
				out.WriteString(marker) // unterminated quote: redact the tail
				return out.String()
			}
			out.WriteString(marker) // includes the quotes
			i = e + 1
			continue
		}
		e := m
		for e < len(msg) {
			if msg[e] == '\\' && e+1 < len(msg) {
				e += 2 // escaped byte (e.g. '\ ') belongs to the value
				continue
			}
			if strings.ContainsRune(" \t,'\")]", rune(msg[e])) {
				break
			}
			e++
		}
		out.WriteString(marker)
		i = e
	}
	return out.String()
}

func isKeywordChar(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
