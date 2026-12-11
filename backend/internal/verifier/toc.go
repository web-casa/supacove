package verifier

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/web-casa/supacove/backend/internal/pgclient"
)

// TOCEntry represents one parsed non-comment line from `pg_restore --list`.
type TOCEntry struct {
	DumpID   int
	TableOID uint64
	ObjOID   uint64
	Desc     string
	Schema   string
	Tag      string
	Owner    string
	RawLine  string
}

// ParsedTOC holds the archive-authoritative expected object inventory extracted
// from `pg_restore --list`. Because it comes straight from the committed dump
// archive, it is 100% consistent with pg_dump's MVCC snapshot.
type ParsedTOC struct {
	Parsed        bool
	ParseWarning  string
	Entries       []TOCEntry
	Tables        map[string]struct{} // schema.table
	TableData     map[string]struct{} // schema.table
	Views         map[string]struct{} // schema.view
	MatViews      map[string]struct{} // schema.matview
	Sequences     map[string]struct{} // schema.seq
	ForeignTables map[string]struct{} // schema.ftable
	Indexes       map[string]struct{} // schema.index
	Triggers      map[string]struct{} // schema.table trigger
	Routines      map[string]int      // schema.funcname -> overload count
	Extensions    map[string]struct{} // extname
	Blobs         int
	largeObjMeta  int
	blobData      int
}

// knownTOCDescs lists PostgreSQL pg_restore --list object descriptors sorted
// longest-first so multi-word types match unambiguously before shorter prefixes.
var knownTOCDescs = func() []string {
	descs := []string{
		"PUBLICATION TABLES IN SCHEMA",
		"TEXT SEARCH CONFIGURATION",
		"TEXT SEARCH DICTIONARY",
		"MATERIALIZED VIEW DATA",
		"TEXT SEARCH TEMPLATE",
		"FOREIGN DATA WRAPPER",
		"DATABASE PROPERTIES",
		"PROCEDURAL LANGUAGE",
		"TEXT SEARCH PARSER",
		"SEQUENCE OWNED BY",
		"PUBLICATION TABLE",
		"MATERIALIZED VIEW",
		"CHECK CONSTRAINT",
		"STATISTICS DATA",
		"OPERATOR FAMILY",
		"OPERATOR CLASS",
		"FOREIGN SERVER",
		"SECURITY LABEL",
		"BLOB COMMENTS",
		"BLOB METADATA",
		"EVENT TRIGGER",
		"FK CONSTRAINT",
		"FOREIGN TABLE",
		"ACCESS METHOD",
		"PARAMETER ACL",
		"USER MAPPING",
		"ROW SECURITY",
		"SEQUENCE SET",
		"LARGE OBJECT",
		"TABLE ATTACH",
		"INDEX ATTACH",
		"BLOB COMMENT",
		"DEFAULT ACL",
		"SUBSCRIPTION",
		"PUBLICATION",
		"SHELL TYPE",
		"TABLE DATA",
		"CONSTRAINT",
		"STATISTICS",
		"STDSTRINGS",
		"SEARCHPATH",
		"CONVERSION",
		"EXTENSION",
		"COLLATION",
		"AGGREGATE",
		"PROCEDURE",
		"TRANSFORM",
		"BLOB DATA",
		"SEQUENCE",
		"DATABASE",
		"FUNCTION",
		"ENCODING",
		"OPERATOR",
		"LANGUAGE",
		"COMMENT",
		"DEFAULT",
		"TRIGGER",
		"DOMAIN",
		"SCHEMA",
		"POLICY",
		"SERVER",
		"TABLE",
		"INDEX",
		"SHELL",
		"BLOBS",
		"RULE",
		"TYPE",
		"VIEW",
		"CAST",
		"BLOB",
		"ACL",
	}
	sort.Slice(descs, func(i, j int) bool {
		if len(descs[i]) != len(descs[j]) {
			return len(descs[i]) > len(descs[j])
		}
		return descs[i] < descs[j]
	})
	return descs
}()

// ParseTOC strictly parses `pg_restore --list` output. Any non-comment line
// that fails header/descriptor validation (e.g., an identifier with an embedded
// newline splitting a TOC line, or a test stub emitting non-TOC text) causes
// Parsed=false so callers degrade safely instead of trusting malformed input.
func ParseTOC(raw string) *ParsedTOC {
	p := &ParsedTOC{
		Tables:        make(map[string]struct{}),
		TableData:     make(map[string]struct{}),
		Views:         make(map[string]struct{}),
		MatViews:      make(map[string]struct{}),
		Sequences:     make(map[string]struct{}),
		ForeignTables: make(map[string]struct{}),
		Indexes:       make(map[string]struct{}),
		Triggers:      make(map[string]struct{}),
		Routines:      make(map[string]int),
		Extensions:    make(map[string]struct{}),
	}
	sawArchiveHeader := false
	lineNo := 0
	for rawLine := range strings.SplitSeq(raw, "\n") {
		lineNo++
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, ";") {
			if strings.Contains(trimmed, "Archive created at") || strings.Contains(trimmed, "TOC Entries:") {
				sawArchiveHeader = true
			}
			continue
		}
		entry, ok := parseTOCLine(line)
		if !ok {
			p.Parsed = false
			p.ParseWarning = fmt.Sprintf("unparseable TOC line %d; falling back to catalog-only checks", lineNo)
			return p
		}
		p.Entries = append(p.Entries, entry)
		p.indexEntry(entry)
	}
	if len(p.Entries) == 0 && !sawArchiveHeader {
		p.Parsed = false
		p.ParseWarning = "pg_restore --list returned no recognizable TOC entries"
		return p
	}
	p.Parsed = true
	return p
}

// parseTOCLine parses `<dumpId>; <tableOid> <objOid> <DESC> <schema> <tag> <owner>`.
func parseTOCLine(line string) (TOCEntry, bool) {
	semi := strings.IndexByte(line, ';')
	if semi <= 0 {
		return TOCEntry{}, false
	}
	dumpID, err := strconv.Atoi(strings.TrimSpace(line[:semi]))
	if err != nil || dumpID <= 0 {
		return TOCEntry{}, false
	}
	rest := strings.TrimLeft(line[semi+1:], " ")
	sp1 := strings.IndexByte(rest, ' ')
	if sp1 <= 0 {
		return TOCEntry{}, false
	}
	tableOID, err := strconv.ParseUint(rest[:sp1], 10, 64)
	if err != nil {
		return TOCEntry{}, false
	}
	rest = strings.TrimLeft(rest[sp1+1:], " ")
	sp2 := strings.IndexByte(rest, ' ')
	if sp2 <= 0 {
		return TOCEntry{}, false
	}
	objOID, err := strconv.ParseUint(rest[:sp2], 10, 64)
	if err != nil {
		return TOCEntry{}, false
	}
	rest = strings.TrimLeft(rest[sp2+1:], " ")

	desc := ""
	afterDesc := ""
	for _, cand := range knownTOCDescs {
		if strings.HasPrefix(rest, cand) {
			if len(rest) == len(cand) {
				desc = cand
				afterDesc = ""
				break
			}
			if rest[len(cand)] == ' ' {
				desc = cand
				afterDesc = strings.TrimLeft(rest[len(cand)+1:], " ")
				break
			}
		}
	}
	if desc == "" {
		return TOCEntry{}, false
	}

	schema, tag, owner := splitTOCTail(afterDesc)
	return TOCEntry{
		DumpID:   dumpID,
		TableOID: tableOID,
		ObjOID:   objOID,
		Desc:     desc,
		Schema:   schema,
		Tag:      tag,
		Owner:    owner,
		RawLine:  line,
	}, true
}

// splitTOCTail splits `<schema> <tag> <owner>` printed by pg_restore --list.
// Schema is the first token ("-" when absent); owner is the final token
// (PostgreSQL omits owner on some entries or prints "-" when unset); tag is
// everything in between (preserving spaces in function signatures or quoted names).
func splitTOCTail(s string) (schema, tag, owner string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", ""
	}
	firstSpace := strings.IndexByte(s, ' ')
	if firstSpace < 0 {
		return s, "", ""
	}
	schema = s[:firstSpace]
	rem := strings.TrimSpace(s[firstSpace+1:])
	if rem == "" {
		return schema, "", ""
	}
	lastSpace := strings.LastIndexByte(rem, ' ')
	if lastSpace < 0 {
		return schema, rem, ""
	}
	tag = strings.TrimSpace(rem[:lastSpace])
	owner = strings.TrimSpace(rem[lastSpace+1:])
	return schema, tag, owner
}

func qualName(schema, name string) string {
	return schema + "." + name
}

func isSystemSchema(schema string) bool {
	return schema == "" || schema == "-" ||
		schema == "pg_catalog" || schema == "information_schema" || schema == "pg_toast" ||
		strings.HasPrefix(schema, "pg_temp_") || strings.HasPrefix(schema, "pg_toast_temp_") ||
		pgclient.IsTimescaleInternalSchema(schema)
}

func (p *ParsedTOC) indexEntry(e TOCEntry) {
	switch e.Desc {
	case "TABLE":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.Tables[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "TABLE DATA":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.TableData[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "VIEW":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.Views[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "MATERIALIZED VIEW":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.MatViews[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "SEQUENCE":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.Sequences[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "FOREIGN TABLE":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.ForeignTables[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "INDEX":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.Indexes[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "TRIGGER":
		// pg_restore --list prints TRIGGER tag as "<table_name> <trigger_name>".
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			p.Triggers[qualName(e.Schema, e.Tag)] = struct{}{}
		}
	case "FUNCTION", "PROCEDURE":
		if !isSystemSchema(e.Schema) && e.Tag != "" {
			fn := e.Tag
			if idx := strings.IndexByte(fn, '('); idx > 0 {
				fn = strings.TrimSpace(fn[:idx])
			}
			if fn != "" {
				p.Routines[qualName(e.Schema, fn)]++
			}
		}
	case "EXTENSION":
		if e.Tag != "" {
			p.Extensions[e.Tag] = struct{}{}
		}
	case "LARGE OBJECT", "BLOB METADATA":
		// PG <=15 emits one "LARGE OBJECT"/"BLOB" (TableOID 2613) per LO; PG 16+
		// batches up to 1000 LOs per "BLOB METADATA" group (e.g. "16618..16667").
		// Counting 1 per metadata entry establishes a safe non-zero lower bound
		// even when OID ranges contain gaps from deleted LOs.
		p.largeObjMeta++
		p.Blobs = max(p.largeObjMeta, p.blobData)
	case "BLOB":
		// In real pg_dump, "BLOB" with TableOID=2613 (pg_largeobject_metadata) is
		// a metadata entry paired with a "BLOBS" (TableOID=0) data entry; only
		// count TableOID==0 as data so a single-LO PG 16-19 dump (BLOB + BLOBS)
		// is never double-counted as 2 blobs.
		if e.TableOID != 0 {
			p.largeObjMeta++
		} else {
			p.blobData++
		}
		p.Blobs = max(p.largeObjMeta, p.blobData)
	case "BLOBS", "BLOB DATA":
		p.blobData++
		p.Blobs = max(p.largeObjMeta, p.blobData)
	}
}

// FilterSupabaseTOC applies the same strict two-pass structured rule used by
// recovery/kit.go: only omit ACL entries for graphql_public.graphql(...) or
// graphql_public.get_schema_version(...) when the corresponding FUNCTION entry
// is NOT present in the archive. Matching operates exclusively on parsed
// descriptor/schema/tag fields — never raw line substring matching.
func FilterSupabaseTOC(parsed *ParsedTOC, raw string) (filtered string, skipped int) {
	if parsed == nil || !parsed.Parsed {
		return raw, 0
	}
	hasGraphqlFn := false
	hasSchemaVerFn := false
	for _, e := range parsed.Entries {
		if e.Desc == "FUNCTION" && e.Schema == "graphql_public" {
			if strings.HasPrefix(e.Tag, "graphql(") {
				hasGraphqlFn = true
			} else if strings.HasPrefix(e.Tag, "get_schema_version(") {
				hasSchemaVerFn = true
			}
		}
	}
	skipDumpIDs := make(map[int]struct{})
	for _, e := range parsed.Entries {
		if e.Desc != "ACL" || e.Schema != "graphql_public" {
			continue
		}
		if !hasGraphqlFn && strings.HasPrefix(e.Tag, "FUNCTION graphql(") {
			skipDumpIDs[e.DumpID] = struct{}{}
		} else if !hasSchemaVerFn && strings.HasPrefix(e.Tag, "FUNCTION get_schema_version(") {
			skipDumpIDs[e.DumpID] = struct{}{}
		}
	}
	if len(skipDumpIDs) == 0 {
		return raw, 0
	}
	var out strings.Builder
	for rawLine := range strings.SplitSeq(raw, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if e, ok := parseTOCLine(line); ok {
			if _, drop := skipDumpIDs[e.DumpID]; drop {
				skipped++
				continue
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String(), skipped
}

// FilterPublicSchemaTOC omits `SCHEMA - public` from a `pg_restore --use-list`
// TOC. When `pg_dump --schema=public` is used, pg_dump explicitly emits
// `CREATE SCHEMA public;`, which fails under `pg_restore --exit-on-error`
// against a freshly created database that already inherits `public` from
// template1. ACL and COMMENT entries on `public` are unaffected.
func FilterPublicSchemaTOC(parsed *ParsedTOC, raw string) (filtered string, skipped int) {
	if parsed == nil || !parsed.Parsed {
		return raw, 0
	}
	dropIDs := make(map[int]struct{})
	for _, e := range parsed.Entries {
		if e.Desc == "SCHEMA" && e.Schema == "-" && e.Tag == "public" {
			dropIDs[e.DumpID] = struct{}{}
		}
	}
	if len(dropIDs) == 0 {
		return raw, 0
	}
	var out strings.Builder
	for rawLine := range strings.SplitSeq(raw, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if e, ok := parseTOCLine(line); ok {
			if _, drop := dropIDs[e.DumpID]; drop {
				skipped++
				continue
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String(), skipped
}

// FilterRestoreTOC strips potentially dangerous DDL-hook TOC entries
// (`EVENT TRIGGER` and `SHELL`) from every restore (Pi Review P0-1: preventing
// archive-supplied event triggers from executing as superuser during pg_restore
// DDL), and additionally applies FilterSupabaseTOC when isSupabase is true.
func FilterRestoreTOC(parsed *ParsedTOC, raw string, isSupabase bool) (filtered string, skippedSupabase int, skippedUnsafe int) {
	if parsed == nil || !parsed.Parsed {
		return raw, 0, 0
	}
	cur := raw
	if isSupabase {
		cur, skippedSupabase = FilterSupabaseTOC(parsed, cur)
	}
	unsafeIDs := make(map[int]struct{})
	for _, e := range parsed.Entries {
		if e.Desc == "EVENT TRIGGER" || e.Desc == "SHELL" {
			unsafeIDs[e.DumpID] = struct{}{}
		}
	}
	if len(unsafeIDs) == 0 {
		return cur, skippedSupabase, 0
	}
	var out strings.Builder
	for rawLine := range strings.SplitSeq(cur, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if e, ok := parseTOCLine(line); ok {
			if _, drop := unsafeIDs[e.DumpID]; drop {
				skippedUnsafe++
				continue
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String(), skippedSupabase, skippedUnsafe
}

var unsafeTOCLineRe = regexp.MustCompile(`^\s*\d+;\s+\d+\s+\d+\s+(EVENT TRIGGER|SHELL)(\s|$)`)

// StripUnsafeTOCLines is a line-level safety fallback that strips EVENT TRIGGER
// and SHELL entries from raw `pg_restore --list` output even when strict full
// TOC parsing did not succeed (e.g. exotic descriptors; Codex Review P1-1).
func StripUnsafeTOCLines(raw string) (filtered string, skipped int) {
	var out strings.Builder
	for rawLine := range strings.SplitSeq(raw, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if unsafeTOCLineRe.MatchString(line) {
			skipped++
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	if skipped == 0 {
		return raw, 0
	}
	return out.String(), skipped
}
