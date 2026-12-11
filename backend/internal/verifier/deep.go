package verifier

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/web-casa/supacove/backend/internal/pgclient"
)

const (
	// ReportVersion is bumped on breaking changes to VerifyReport JSON.
	ReportVersion = 1
	// MaxReportBytes enforces a hard upper bound on persisted verify_report JSON.
	MaxReportBytes = 64 << 10
	// MaxReportTables caps how many per-table entries are stored in VerifyReport.
	MaxReportTables = 50
	// MaxReportMissingObjects caps listed missing object names.
	MaxReportMissingObjects = 100

	// Bounded exact COUNT(*) scan budget (Pi Review P1-6 fix): guarantees row
	// verification completes in seconds even on multi-GB databases.
	exactCountMaxTableBytes    int64 = 64 << 20  // 64 MiB per table
	exactCountTotalBudgetBytes int64 = 512 << 20 // 512 MiB cumulative across all exact COUNT(*)
	exactCountMaxTables              = 500

	// SilentEmptyMinRows requires BOTH source reltuples >= 100 AND real-time
	// pg_stat_all_tables.n_live_tup >= 100 before flagging a restored 0-row
	// table as a failure (Pi Review P1-4 + User Decision 4-A).
	SilentEmptyMinRows int64 = 100
)

// SourceTableBaseline carries one table's catalog metadata recorded in the
// manifest at backup time (before pg_dump's snapshot).
type SourceTableBaseline struct {
	Schema      string
	Name        string
	RelKind     string // "r" or "p"
	IsPartition bool
	EstRows     int64
	LiveTuples  int64
	SizeBytes   int64
}

// VerifyReport is the structured deep-verification proof persisted per job.
type VerifyReport struct {
	Version            int              `json:"version"`
	VerifierMode       string           `json:"verifierMode,omitempty"`       // "embedded" | "external"
	PreloadedLibraries []string         `json:"preloadedLibraries,omitempty"` // dynamic shared_preload_libraries used
	TimescaleDBHooks   bool             `json:"timescaledbHooks,omitempty"`   // true when pre/post_restore hooks ran
	ChecksSkipped      []string         `json:"checksSkipped,omitempty"`      // e.g. ["acl"] on external --no-acl
	TOCParsed          bool             `json:"tocParsed"`
	TableCountBasis    string           `json:"tableCountBasis"` // "toc_user_objects" | "pg_tables_legacy"
	SkippedTOCEntries  int              `json:"skippedTocEntries,omitempty"`
	Objects            ObjectSummary    `json:"objects"`
	Rows               RowSummary       `json:"rows"`
	MissingObjects     []string         `json:"missingObjects,omitempty"`
	InvalidIndexes     []string         `json:"invalidIndexes,omitempty"`
	Tables             []TableRowCheck  `json:"tables,omitempty"`
	TablesTruncated    bool             `json:"tablesTruncated,omitempty"`
	ExcludedDataTables []string         `json:"excludedDataTables,omitempty"`
	SQLChecks          []SQLCheckResult `json:"sqlChecks,omitempty"`
	Warnings           []string         `json:"warnings,omitempty"`
}

// ObjectSummary summarizes expected (archive TOC) vs restored catalog objects
// (excluding system schemas and extension-owned member objects).
type ObjectSummary struct {
	TablesExpected        int `json:"tablesExpected"`
	TablesRestored        int `json:"tablesRestored"`
	PartitionedTables     int `json:"partitionedTables"`
	ViewsExpected         int `json:"viewsExpected"`
	ViewsRestored         int `json:"viewsRestored"`
	MatViewsExpected      int `json:"matviewsExpected"`
	MatViewsRestored      int `json:"matviewsRestored"`
	SequencesExpected     int `json:"sequencesExpected"`
	SequencesRestored     int `json:"sequencesRestored"`
	ForeignTablesExpected int `json:"foreignTablesExpected"`
	ForeignTablesRestored int `json:"foreignTablesRestored"`
	IndexesExpected       int `json:"indexesExpected"`
	IndexesRestored       int `json:"indexesRestored"`
	InvalidIndexes        int `json:"invalidIndexes"`
	TriggersExpected      int `json:"triggersExpected"`
	TriggersRestored      int `json:"triggersRestored"`
	RoutinesExpected      int `json:"routinesExpected"`
	RoutinesRestored      int `json:"routinesRestored"`
	ExtensionsExpected    int `json:"extensionsExpected"`
	ExtensionsRestored    int `json:"extensionsRestored"`
	LargeObjectsExpected  int `json:"largeObjectsExpected"`
	LargeObjectsRestored  int `json:"largeObjectsRestored"`
}

// RowSummary summarizes per-table row verification across all physical tables.
type RowSummary struct {
	TotalRestored      int64    `json:"totalRestored"`
	ExactCountedTables int      `json:"exactCountedTables"`
	StatCountedTables  int      `json:"statCountedTables"`
	EmptyViolations    []string `json:"emptyViolations,omitempty"`
}

// TableRowCheck reports one restored physical table's row verification.
type TableRowCheck struct {
	Schema        string `json:"schema"`
	Name          string `json:"name"`
	SourceEstRows *int64 `json:"sourceEstRows,omitempty"`
	RestoredRows  int64  `json:"restoredRows"`
	CountMode     string `json:"countMode"` // "exact" | "stat_ins" | "exists_nonzero"
	Status        string `json:"status"`    // "passed" | "empty_violation" | "data_excluded"
}

// MarshalReportBounded serializes r to JSON guaranteed <= maxBytes by trimming
// non-violating table rows if needed while preserving all failures & summaries.
func MarshalReportBounded(r *VerifyReport, maxBytes int) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = MaxReportBytes
	}
	cp := *r
	if cp.Version == 0 {
		cp.Version = ReportVersion
	}
	b, err := json.Marshal(&cp)
	if err != nil {
		return nil, err
	}
	if len(b) <= maxBytes {
		return b, nil
	}
	// Preserve failing tables first, trim tail until under budget.
	tables := append([]TableRowCheck(nil), cp.Tables...)
	for len(tables) > 0 && len(b) > maxBytes {
		cut := len(tables) / 2
		if cut == len(tables) {
			cut = len(tables) - 1
		}
		tables = tables[:cut]
		cp.Tables = tables
		cp.TablesTruncated = true
		b, err = json.Marshal(&cp)
		if err != nil {
			return nil, err
		}
	}
	if len(b) <= maxBytes {
		return b, nil
	}
	// Extreme fallback: trim auxiliary lists until strictly <= maxBytes (Pi P2-1).
	trimSlice := func(s []string, n int) []string {
		if len(s) > n {
			return s[:n]
		}
		return s
	}
	for _, capN := range []int{20, 10, 5, 1, 0} {
		cp.MissingObjects = trimSlice(cp.MissingObjects, capN)
		cp.InvalidIndexes = trimSlice(cp.InvalidIndexes, capN)
		cp.Rows.EmptyViolations = trimSlice(cp.Rows.EmptyViolations, capN)
		cp.Warnings = trimSlice(cp.Warnings, capN)
		if capN == 0 && len(cp.SQLChecks) > 10 {
			cp.SQLChecks = cp.SQLChecks[:10]
		}
		b, err = json.Marshal(&cp)
		if err != nil || len(b) <= maxBytes {
			return b, err
		}
	}
	return b, nil
}

type restoredCatalog struct {
	tables            map[string]struct{}
	partitionedTables int
	views             map[string]struct{}
	matViews          map[string]struct{}
	sequences         map[string]struct{}
	foreignTables     map[string]struct{}
	indexes           map[string]struct{}
	invalidIndexes    []string
	triggers          map[string]struct{}
	routines          map[string]int
	largeObjects      int
}

const catalogAuditSQL = `
SELECT 'REL', c.relkind::text, n.nspname, c.relname, ''
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname NOT IN (` + pgclient.ExcludedInternalSchemasSQL + `)
  AND n.nspname NOT LIKE 'pg_temp_%'
  AND n.nspname NOT LIKE 'pg_toast_temp_%'
  AND c.relkind IN ('r','p','v','m','S','f','i','I')
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
  )
UNION ALL
SELECT 'BADIDX', '', n.nspname, c.relname, ''
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname NOT IN (` + pgclient.ExcludedInternalSchemasSQL + `)
  AND n.nspname NOT LIKE 'pg_temp_%'
  AND (NOT i.indisvalid OR NOT i.indisready)
UNION ALL
SELECT 'TRG', '', n.nspname, c.relname || ' ' || t.tgname, ''
FROM pg_trigger t
JOIN pg_class c ON c.oid = t.tgrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE NOT t.tgisinternal
  AND t.tgparentid = 0
  AND n.nspname NOT IN (` + pgclient.ExcludedInternalSchemasSQL + `)
  AND n.nspname NOT LIKE 'pg_temp_%'
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.classid = 'pg_trigger'::regclass AND d.objid = t.oid AND d.deptype = 'e'
  )
UNION ALL
SELECT 'PROC', p.prokind::text, n.nspname, p.proname, ''
FROM pg_proc p
JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE n.nspname NOT IN (` + pgclient.ExcludedInternalSchemasSQL + `)
  AND n.nspname NOT LIKE 'pg_temp_%'
  AND p.prokind IN ('f','p')
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e'
  )
UNION ALL
SELECT 'LO', '', '', count(*)::text, ''
FROM pg_largeobject_metadata;
`

const physTablesListSQL = `
SELECT n.nspname,
       c.relname,
       COALESCE(pg_relation_size(c.oid), 0)::bigint AS sz,
       COALESCE(st.n_tup_ins, 0)::bigint            AS ins
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_stat_all_tables st ON st.relid = c.oid
WHERE n.nspname NOT IN (` + pgclient.ExcludedInternalSchemasSQL + `)
  AND n.nspname NOT LIKE 'pg_temp_%'
  AND n.nspname NOT LIKE 'pg_toast_temp_%'
  AND c.relkind = 'r'
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
  )
ORDER BY COALESCE(pg_relation_size(c.oid), 0) ASC, n.nspname ASC, c.relname ASC;
`

// collectRestoredCatalog inspects the restored throwaway PG instance's system
// catalogs (excluding system + TimescaleDB internal schemas and extension-owned objects).
func (v *Verifier) collectRestoredCatalog(ctx context.Context, env []string, sockDir string) (*restoredCatalog, error) {
	out, err := v.runOutputStrict(ctx, env, maxStructuredOutputBytes, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres",
		"-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1",
		"-c", catalogAuditSQL)
	if err != nil {
		return nil, err
	}
	return parseRestoredCatalog(out), nil
}

func parseRestoredCatalog(out string) *restoredCatalog {
	cat := &restoredCatalog{
		tables:        make(map[string]struct{}),
		views:         make(map[string]struct{}),
		matViews:      make(map[string]struct{}),
		sequences:     make(map[string]struct{}),
		foreignTables: make(map[string]struct{}),
		indexes:       make(map[string]struct{}),
		triggers:      make(map[string]struct{}),
		routines:      make(map[string]int),
	}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x1f")
		if len(parts) < 4 {
			continue
		}
		kind, sub, schema, name := parts[0], parts[1], parts[2], parts[3]
		switch kind {
		case "REL":
			qn := qualName(schema, name)
			switch sub {
			case "r":
				cat.tables[qn] = struct{}{}
			case "p":
				cat.tables[qn] = struct{}{}
				cat.partitionedTables++
			case "v":
				cat.views[qn] = struct{}{}
			case "m":
				cat.matViews[qn] = struct{}{}
			case "S":
				cat.sequences[qn] = struct{}{}
			case "f":
				cat.foreignTables[qn] = struct{}{}
			case "i", "I":
				cat.indexes[qn] = struct{}{}
			}
		case "BADIDX":
			cat.invalidIndexes = append(cat.invalidIndexes, qualName(schema, name))
		case "TRG":
			cat.triggers[qualName(schema, name)] = struct{}{}
		case "PROC":
			cat.routines[qualName(schema, name)]++
		case "LO":
			if n, err := strconv.Atoi(strings.TrimSpace(name)); err == nil {
				cat.largeObjects = n
			}
		}
	}
	sort.Strings(cat.invalidIndexes)
	return cat
}

type restoredTableRow struct {
	schema string
	name   string
	rows   int64
	mode   string // "exact" | "stat_ins" | "exists_nonzero"
}

func quotePGIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// collectRestoredRowCounts counts rows on all physical user tables (relkind='r',
// excluding extension-owned tables) using a bounded byte/table budget:
//  1. Catalog-only query (as verifier, zero user table access) lists all
//     physical user tables ordered by relation size ascending.
//  2. Actual table reads (`SELECT count(*)` / `SELECT EXISTS`) execute inside
//     an explicit READ ONLY transaction as unprivileged `sb_verify_reader`
//     (after hardenRestoredSandbox stripped superuser ownership — Pi P0-1/P1-5).
func (v *Verifier) collectRestoredRowCounts(ctx context.Context, env []string, sockDir string) ([]restoredTableRow, error) {
	listOut, err := v.runOutputStrict(ctx, env, maxStructuredOutputBytes, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres",
		"-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1",
		"-c", physTablesListSQL)
	if err != nil {
		return nil, err
	}
	return runBudgetedRowAudit(listOut, "", func(sqlText string) (string, error) {
		return v.runOutput(ctx, env, "psql",
			"-h", sockDir, "-U", "sb_verify_reader", "-d", "postgres",
			"-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1",
			"-c", sqlText)
	})
}

// runBudgetedRowAudit executes budgeted exact COUNT(*) and EXISTS probes using
// the caller-supplied read-only runner (shared by embedded and external verifiers).
func runBudgetedRowAudit(listOut string, txPrefixSQL string, runReadSQL func(sqlText string) (string, error)) ([]restoredTableRow, error) {
	type physTable struct {
		schema string
		name   string
		sz     int64
		ins    int64
	}
	var tables []physTable
	for line := range strings.SplitSeq(listOut, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\x1f")
		if len(parts) != 4 {
			continue
		}
		sz, err1 := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		ins, err2 := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		tables = append(tables, physTable{schema: parts[0], name: parts[1], sz: sz, ins: ins})
	}
	if len(tables) == 0 {
		return nil, nil
	}

	results := make([]restoredTableRow, len(tables))
	var exactIdx []int
	var existsIdx []int
	var exactBytes int64
	for i, tb := range tables {
		if len(exactIdx) < exactCountMaxTables && tb.sz <= exactCountMaxTableBytes && (exactBytes+tb.sz) <= exactCountTotalBudgetBytes {
			exactIdx = append(exactIdx, i)
			exactBytes += tb.sz
		} else if tb.ins > 0 {
			results[i] = restoredTableRow{schema: tb.schema, name: tb.name, rows: tb.ins, mode: "stat_ins"}
		} else {
			existsIdx = append(existsIdx, i)
		}
	}

	runProbeBatch := func(indices []int, existsOnly bool) error {
		const batchSize = 100
		for start := 0; start < len(indices); start += batchSize {
			end := min(start+batchSize, len(indices))
			var sb strings.Builder
			sb.WriteString("BEGIN TRANSACTION READ ONLY;\n")
			if txPrefixSQL != "" {
				sb.WriteString(txPrefixSQL)
				if !strings.HasSuffix(txPrefixSQL, "\n") {
					sb.WriteByte('\n')
				}
			}
			sb.WriteString("SET LOCAL statement_timeout = '90s';\nSET LOCAL lock_timeout = '5s';\n")
			for pos, idx := range indices[start:end] {
				if pos > 0 {
					sb.WriteString(" UNION ALL ")
				}
				tb := tables[idx]
				qname := quotePGIdent(tb.schema) + "." + quotePGIdent(tb.name)
				if existsOnly {
					fmt.Fprintf(&sb, "SELECT %d, CASE WHEN EXISTS (SELECT 1 FROM ONLY %s LIMIT 1) THEN 1::bigint ELSE 0::bigint END", idx, qname)
				} else {
					fmt.Fprintf(&sb, "SELECT %d, count(*)::bigint FROM ONLY %s", idx, qname)
				}
			}
			sb.WriteString(";\nROLLBACK;")
			out, qerr := runReadSQL(sb.String())
			if qerr != nil {
				return qerr
			}
			for line := range strings.SplitSeq(out, "\n") {
				line = strings.TrimRight(line, "\r")
				if line == "" {
					continue
				}
				parts := strings.Split(line, "\x1f")
				if len(parts) != 2 {
					continue
				}
				idx, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
				val, e2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
				if e1 != nil || e2 != nil || idx < 0 || idx >= len(tables) {
					continue
				}
				tb := tables[idx]
				mode := "exact"
				if existsOnly && val > 0 {
					mode = "exists_nonzero"
				}
				results[idx] = restoredTableRow{schema: tb.schema, name: tb.name, rows: val, mode: mode}
			}
		}
		return nil
	}

	if err := runProbeBatch(exactIdx, false); err != nil {
		return nil, err
	}
	if err := runProbeBatch(existsIdx, true); err != nil {
		return nil, err
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].rows != results[j].rows {
			return results[i].rows > results[j].rows
		}
		if results[i].schema != results[j].schema {
			return results[i].schema < results[j].schema
		}
		return results[i].name < results[j].name
	})
	return results, nil
}

// evaluateDeepChecks reconciles archive TOC, restored catalog, bounded row
// counts, source baselines, and optional SQL checks into a VerifyReport plus
// any terminal failure reasons.
func evaluateDeepChecks(
	parsed *ParsedTOC,
	skippedTOC int,
	cat *restoredCatalog,
	rowAudit []restoredTableRow,
	input Input,
	extInstalled int,
	sqlResults []SQLCheckResult,
) (*VerifyReport, []string) {
	rep := &VerifyReport{
		Version:           ReportVersion,
		TOCParsed:         parsed != nil && parsed.Parsed,
		TableCountBasis:   "pg_tables_legacy",
		SkippedTOCEntries: skippedTOC,
		SQLChecks:         sqlResults,
	}
	if parsed != nil && parsed.ParseWarning != "" {
		rep.Warnings = append(rep.Warnings, parsed.ParseWarning)
	}
	if skippedTOC > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped %d missing-function Supabase ACL TOC entries", skippedTOC))
	}
	if input.HasForeignTables {
		rep.Warnings = append(rep.Warnings, "foreign tables have definitions verified only; external FDW data is not included in pg_dump archives")
	}

	var failures []string

	// Populate restored counts.
	rep.Objects.TablesRestored = len(cat.tables)
	rep.Objects.PartitionedTables = cat.partitionedTables
	rep.Objects.ViewsRestored = len(cat.views)
	rep.Objects.MatViewsRestored = len(cat.matViews)
	rep.Objects.SequencesRestored = len(cat.sequences)
	rep.Objects.ForeignTablesRestored = len(cat.foreignTables)
	rep.Objects.IndexesRestored = len(cat.indexes)
	rep.Objects.InvalidIndexes = len(cat.invalidIndexes)
	rep.Objects.TriggersRestored = len(cat.triggers)
	for _, c := range cat.routines {
		rep.Objects.RoutinesRestored += c
	}
	rep.Objects.ExtensionsExpected = len(input.ExpectedExtensions)
	rep.Objects.ExtensionsRestored = extInstalled
	rep.Objects.LargeObjectsRestored = cat.largeObjects

	// Invalid indexes always fail verification.
	if len(cat.invalidIndexes) > 0 {
		rep.InvalidIndexes = cat.invalidIndexes
		failures = append(failures, fmt.Sprintf("%d invalid/unready index(es) after restore: %s",
			len(cat.invalidIndexes), strings.Join(firstN(cat.invalidIndexes, 5), ", ")))
	}

	// Exact object-set comparison against archive TOC when parsed cleanly.
	if parsed != nil && parsed.Parsed {
		rep.TableCountBasis = "toc_user_objects"
		rep.Objects.TablesExpected = len(parsed.Tables)
		rep.Objects.ViewsExpected = len(parsed.Views)
		rep.Objects.MatViewsExpected = len(parsed.MatViews)
		rep.Objects.SequencesExpected = len(parsed.Sequences)
		rep.Objects.ForeignTablesExpected = len(parsed.ForeignTables)
		rep.Objects.IndexesExpected = len(parsed.Indexes)
		rep.Objects.TriggersExpected = len(parsed.Triggers)
		for _, c := range parsed.Routines {
			rep.Objects.RoutinesExpected += c
		}
		rep.Objects.LargeObjectsExpected = parsed.Blobs

		diffSet := func(kind string, want, got map[string]struct{}) {
			var missing []string
			for k := range want {
				if _, ok := got[k]; !ok {
					missing = append(missing, kind+":"+k)
				}
			}
			sort.Strings(missing)
			for _, m := range missing {
				if len(rep.MissingObjects) < MaxReportMissingObjects {
					rep.MissingObjects = append(rep.MissingObjects, m)
				}
			}
		}
		diffSet("table", parsed.Tables, cat.tables)
		diffSet("view", parsed.Views, cat.views)
		diffSet("matview", parsed.MatViews, cat.matViews)
		diffSet("sequence", parsed.Sequences, cat.sequences)
		diffSet("foreign_table", parsed.ForeignTables, cat.foreignTables)
		diffSet("index", parsed.Indexes, cat.indexes)
		diffSet("trigger", parsed.Triggers, cat.triggers)

		// Compare routines by (schema.name, overload count).
		var missingRoutines []string
		for k, wantCnt := range parsed.Routines {
			if gotCnt := cat.routines[k]; gotCnt < wantCnt {
				missingRoutines = append(missingRoutines, fmt.Sprintf("routine:%s (want %d, got %d)", k, wantCnt, gotCnt))
			}
		}
		sort.Strings(missingRoutines)
		for _, m := range missingRoutines {
			if len(rep.MissingObjects) < MaxReportMissingObjects {
				rep.MissingObjects = append(rep.MissingObjects, m)
			}
		}

		if len(rep.MissingObjects) > 0 {
			failures = append(failures, fmt.Sprintf("%d archive TOC object(s) missing after restore: %s",
				len(rep.MissingObjects), strings.Join(firstN(rep.MissingObjects, 5), ", ")))
		}
		if parsed.Blobs > 0 && cat.largeObjects < parsed.Blobs {
			failures = append(failures, fmt.Sprintf("large object mismatch: archive TOC declares %d, restored %d",
				parsed.Blobs, cat.largeObjects))
		}
	} else if input.HasLargeObjects && cat.largeObjects == 0 {
		rep.Objects.LargeObjectsExpected = 1
		failures = append(failures, "manifest declares large objects, but restored database has 0 large objects")
	}

	// Build excluded-data table lookup (from pg_dump --exclude-table-data).
	excludedDataSet := make(map[string]struct{}, len(input.ExcludedDataTables))
	for _, rel := range input.ExcludedDataTables {
		key := strings.ToLower(strings.TrimSpace(rel))
		if key != "" {
			excludedDataSet[key] = struct{}{}
		}
	}
	if len(excludedDataSet) > 0 {
		rep.ExcludedDataTables = make([]string, 0, len(excludedDataSet))
		for k := range excludedDataSet {
			rep.ExcludedDataTables = append(rep.ExcludedDataTables, k)
		}
		sort.Strings(rep.ExcludedDataTables)
	}

	// Build source baseline map (schema.name -> baseline) for physical tables.
	srcMap := make(map[string]SourceTableBaseline, len(input.SourceTables))
	for _, st := range input.SourceTables {
		if st.RelKind == "r" || st.RelKind == "" {
			srcMap[qualName(st.Schema, st.Name)] = st
		}
	}

	// Aggregate row audit & detect silent empty tables (User Decision 4-A + Pi P1-4).
	var violationTables, okTables []TableRowCheck
	for _, r := range rowAudit {
		rep.Rows.TotalRestored += r.rows
		if r.mode == "exact" {
			rep.Rows.ExactCountedTables++
		} else {
			rep.Rows.StatCountedTables++
		}
		qn := qualName(r.schema, r.name)
		entry := TableRowCheck{
			Schema:       r.schema,
			Name:         r.name,
			RestoredRows: r.rows,
			CountMode:    r.mode,
			Status:       "passed",
		}
		_, dataExcluded := excludedDataSet[strings.ToLower(qn)]
		if src, ok := srcMap[qn]; ok {
			est := src.EstRows
			if est < 0 && src.LiveTuples >= 0 {
				est = src.LiveTuples
			}
			if est >= 0 {
				vEst := est
				entry.SourceEstRows = &vEst
			}
			if dataExcluded {
				entry.Status = "data_excluded"
				okTables = append(okTables, entry)
				continue
			}
			// Require BOTH pg_class.reltuples >= 100 AND real-time n_live_tup >= 100
			// AND presence in archive TOC (when parsed) before flagging a silent
			// empty-table failure — preventing false positives from stale ANALYZE
			// stats after DELETE/TRUNCATE or pre-dump DDL.
			inArchive := parsed == nil || !parsed.Parsed
			if !inArchive {
				_, inArchive = parsed.Tables[qn]
			}
			if inArchive && r.rows == 0 && src.EstRows >= SilentEmptyMinRows && src.LiveTuples >= SilentEmptyMinRows {
				entry.Status = "empty_violation"
				msg := fmt.Sprintf("%s (source est=%d, live=%d, restored=0)", qn, src.EstRows, src.LiveTuples)
				rep.Rows.EmptyViolations = append(rep.Rows.EmptyViolations, msg)
				violationTables = append(violationTables, entry)
				continue
			}
		} else if dataExcluded {
			entry.Status = "data_excluded"
		}
		okTables = append(okTables, entry)
	}

	if len(rep.Rows.EmptyViolations) > 0 {
		sort.Strings(rep.Rows.EmptyViolations)
		failures = append(failures, fmt.Sprintf(
			"silent empty table(s) detected: %s — inspect archive integrity, TOC filtering, or whether --enable-row-security filtered rows",
			strings.Join(firstN(rep.Rows.EmptyViolations, 5), "; ")))
	}

	// Order table list: violations first, then largest restored row counts, capped at MaxReportTables.
	combined := make([]TableRowCheck, 0, len(violationTables)+len(okTables))
	combined = append(combined, violationTables...)
	combined = append(combined, okTables...)
	if len(combined) > MaxReportTables {
		rep.Tables = combined[:MaxReportTables]
		rep.TablesTruncated = true
	} else {
		rep.Tables = combined
	}

	// Evaluate SQL checks.
	var failedChecks []string
	for _, sc := range sqlResults {
		if !sc.Passed {
			reason := sc.Detail
			if sc.Error != "" {
				reason = sc.Error
			}
			failedChecks = append(failedChecks, fmt.Sprintf("%s (%s)", sc.Name, reason))
		}
	}
	if len(failedChecks) > 0 {
		failures = append(failures, fmt.Sprintf("%d/%d custom SQL check(s) failed: %s",
			len(failedChecks), len(sqlResults), strings.Join(firstN(failedChecks, 5), "; ")))
	}

	return rep, failures
}

func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return append(append([]string(nil), s[:n]...), fmt.Sprintf("…(+%d more)", len(s)-n))
}
