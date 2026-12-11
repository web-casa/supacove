package verifier

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTOCAndSupabaseStructuredFilter(t *testing.T) {
	raw := `;
; Archive created at 2026-12-11 02:00:00 UTC
;     TOC Entries: 14
;
10; 2615 2200 SCHEMA - public postgres
11; 3079 16384 EXTENSION - pg_trgm 
12; 1259 16390 TABLE public orders postgres
13; 0 16390 TABLE DATA public orders postgres
14; 1259 16400 TABLE public events postgres
15; 1259 16410 VIEW public active_orders postgres
16; 1259 16420 MATERIALIZED VIEW public order_totals postgres
17; 1259 16430 SEQUENCE public orders_id_seq postgres
18; 1259 16440 FOREIGN TABLE public remote_items postgres
19; 1259 16450 INDEX public idx_orders_created postgres
20; 2620 16460 TRIGGER public orders trg_orders_touch postgres
21; 1255 16470 FUNCTION public calc_total(integer) postgres
22; 1255 16471 FUNCTION public calc_total(integer, text) postgres
23; 1259 16480 TABLE public x ACL graphql_public FUNCTION graphql(1) postgres
24; 0 0 ACL graphql_public FUNCTION graphql(text, text, jsonb, jsonb) supabase_admin
25; 0 0 ACL graphql_public FUNCTION get_schema_version() supabase_admin
26; 2613 16500 LARGE OBJECT - 16500 postgres
27; 0 16500 BLOB - 16500 postgres
28; 0 0 STATISTICS DATA public orders postgres
`
	p := ParseTOC(raw)
	if !p.Parsed {
		t.Fatalf("expected TOC parsed, got warning: %s", p.ParseWarning)
	}
	if len(p.Tables) != 3 {
		t.Fatalf("tables = %d (%v), want 3", len(p.Tables), p.Tables)
	}
	if _, ok := p.Views["public.active_orders"]; !ok {
		t.Fatalf("missing view public.active_orders: %v", p.Views)
	}
	if _, ok := p.MatViews["public.order_totals"]; !ok {
		t.Fatalf("missing matview public.order_totals: %v", p.MatViews)
	}
	if _, ok := p.Sequences["public.orders_id_seq"]; !ok {
		t.Fatalf("missing sequence: %v", p.Sequences)
	}
	if _, ok := p.ForeignTables["public.remote_items"]; !ok {
		t.Fatalf("missing foreign table: %v", p.ForeignTables)
	}
	if _, ok := p.Indexes["public.idx_orders_created"]; !ok {
		t.Fatalf("missing index: %v", p.Indexes)
	}
	if _, ok := p.Triggers["public.orders trg_orders_touch"]; !ok {
		t.Fatalf("missing trigger: %v", p.Triggers)
	}
	if p.Routines["public.calc_total"] != 2 {
		t.Fatalf("routine overload count = %d, want 2", p.Routines["public.calc_total"])
	}
	if p.Blobs != 1 {
		t.Fatalf("blobs = %d, want 1", p.Blobs)
	}

	// Pi P1-1 regression: FilterSupabaseTOC must skip ONLY the two missing-function
	// ACL entries and MUST preserve the table whose name contains the substring.
	filtered, skipped := FilterSupabaseTOC(p, raw)
	if skipped != 2 {
		t.Fatalf("skipped = %d, want 2", skipped)
	}
	if !strings.Contains(filtered, "TABLE public x ACL graphql_public FUNCTION graphql(1)") {
		t.Fatalf("table with adversarial substring in name was wrongly dropped:\n%s", filtered)
	}
	if strings.Contains(filtered, "24; 0 0 ACL graphql_public FUNCTION graphql(") {
		t.Fatalf("missing-function ACL entry 24 was not skipped")
	}

	// When graphql_public.graphql(...) IS present in the archive, its ACL must be kept.
	withFn := raw + "28; 1255 16600 FUNCTION graphql_public graphql(text, text, jsonb, jsonb) supabase_admin\n"
	pWithFn := ParseTOC(withFn)
	filtered2, skipped2 := FilterSupabaseTOC(pWithFn, withFn)
	if skipped2 != 1 {
		t.Fatalf("skipped with graphql fn present = %d, want 1", skipped2)
	}
	if !strings.Contains(filtered2, "24; 0 0 ACL graphql_public FUNCTION graphql(") {
		t.Fatalf("legitimate ACL for present graphql function was wrongly dropped")
	}
}

func TestParseTOCRejectsMalformedLine(t *testing.T) {
	// Embedded newline in identifier splitting a TOC entry (Pi P2-3).
	malformed := "12; 1259 16390 TABLE public orders\n99; 1259 16391 NOT_A_PG_TYPE public evil postgres\n"
	p := ParseTOC(malformed)
	if p.Parsed {
		t.Fatal("expected Parsed=false on malformed TOC line")
	}
	if p.ParseWarning == "" {
		t.Fatal("expected non-empty ParseWarning")
	}
}

func TestValidateReadOnlySQL(t *testing.T) {
	valid := []string{
		"SELECT count(*) > 0 FROM public.orders",
		"SELECT count(*) > 0 FROM public.orders;   ",
		"WITH recent AS (SELECT id FROM public.orders WHERE note <> 'a; DROP TABLE x') SELECT count(*) FROM recent -- trailing comment",
		"/* nested /* block */ comment */ SELECT $$semicolon; inside dollar quote$$",
		`SELECT count(*) FROM "public"."orders"`,
	}
	for _, sql := range valid {
		if _, err := ValidateReadOnlySQL(sql); err != nil {
			t.Errorf("ValidateReadOnlySQL(%q) unexpected error: %v", sql, err)
		}
	}

	invalid := []string{
		"",
		`\dt`,
		"SELECT 1\n\\! id",
		"SELECT 1; DROP TABLE public.orders",
		"DELETE FROM public.orders",
		"INSERT INTO public.orders VALUES (1)",
		"UPDATE public.orders SET x = 1",
		"SELECT pg_read_file('/etc/passwd')",
		"SELECT pg_sleep(10)",
		"COPY public.orders TO PROGRAM 'id'",
		"DO $$ BEGIN END $$",
		"SELECT * FROM public.orders /* unclosed",
		"SELECT 'unterminated",
		"SELECT (1 + 2",
		"SELECT 1) AS x",
	}
	for _, sql := range invalid {
		if _, err := ValidateReadOnlySQL(sql); err == nil {
			t.Errorf("ValidateReadOnlySQL(%q) succeeded, want rejection", sql)
		}
	}

	// Duplicate name & count cap check.
	if _, err := NormalizeAndValidateSQLChecks([]SQLCheck{
		{Name: "Orders", SQL: "SELECT 1", Expect: "truthy"},
		{Name: "orders", SQL: "SELECT 2", Expect: "truthy"},
	}); err == nil {
		t.Fatal("expected duplicate check name rejection")
	}
}

func TestEvaluateDeepChecksSilentEmptyStaleStatsAndBoundedMarshal(t *testing.T) {
	parsed := ParseTOC("12; 1259 16390 TABLE public orders postgres\n13; 1259 16391 TABLE public cleared postgres\n14; 1259 16392 INDEX public idx_orders postgres\n")
	cat := &restoredCatalog{
		tables: map[string]struct{}{
			"public.orders":  {},
			"public.cleared": {},
		},
		views:          map[string]struct{}{},
		matViews:       map[string]struct{}{},
		sequences:      map[string]struct{}{},
		foreignTables:  map[string]struct{}{},
		indexes:        map[string]struct{}{"public.idx_orders": {}},
		invalidIndexes: []string{"public.idx_broken"},
		triggers:       map[string]struct{}{},
		routines:       map[string]int{},
	}
	rowAudit := []restoredTableRow{
		{schema: "public", name: "orders", rows: 0, mode: "exact"},
		{schema: "public", name: "cleared", rows: 0, mode: "exact"},
	}
	input := Input{
		SourceTables: []SourceTableBaseline{
			// True silent empty table: BOTH reltuples and real-time liveTuples >= 100
			{Schema: "public", Name: "orders", RelKind: "r", EstRows: 500, LiveTuples: 480},
			// Legitimately truncated/deleted before dump: reltuples stale=500, liveTuples=0 -> MUST NOT fail (Pi P1-4)
			{Schema: "public", Name: "cleared", RelKind: "r", EstRows: 500, LiveTuples: 0},
		},
	}

	rep, failures := evaluateDeepChecks(parsed, 0, cat, rowAudit, input, 0, nil)
	if len(rep.Rows.EmptyViolations) != 1 || !strings.Contains(rep.Rows.EmptyViolations[0], "public.orders") {
		t.Fatalf("EmptyViolations = %v, want only public.orders", rep.Rows.EmptyViolations)
	}
	if len(rep.InvalidIndexes) != 1 || rep.InvalidIndexes[0] != "public.idx_broken" {
		t.Fatalf("InvalidIndexes = %v, want [public.idx_broken]", rep.InvalidIndexes)
	}
	if len(failures) != 2 {
		t.Fatalf("failures = %v, want 2 (invalid index + silent empty)", failures)
	}
	// Violating table must be sorted first in report.Tables.
	if len(rep.Tables) != 2 || rep.Tables[0].Name != "orders" || rep.Tables[0].Status != "empty_violation" {
		t.Fatalf("Tables ordering = %+v, want orders (empty_violation) first", rep.Tables)
	}

	// Bounded marshal must stay within tight budget while keeping violations.
	big := *rep
	for i := 0; i < 400; i++ {
		big.Tables = append(big.Tables, TableRowCheck{
			Schema: "public", Name: strings.Repeat("t", 40), RestoredRows: int64(i), CountMode: "exact", Status: "passed",
		})
	}
	b, err := MarshalReportBounded(&big, 2048)
	if err != nil {
		t.Fatalf("MarshalReportBounded: %v", err)
	}
	if len(b) > 2048 {
		t.Fatalf("marshaled report %d bytes exceeds cap 2048", len(b))
	}
	if !strings.Contains(string(b), "empty_violation") {
		t.Fatal("bounded trim dropped empty_violation entry")
	}
}

func TestCheckDiskBudgetUsesSourcePhysicalBytes(t *testing.T) {
	dir := t.TempDir()
	art := filepath.Join(dir, "tiny.dump.age")
	if err := os.WriteFile(art, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Tiny ciphertext passes when physical size is 0.
	if err := checkDiskBudget(dir, art, 0); err != nil {
		t.Fatalf("expected tiny artifact to pass disk budget: %v", err)
	}
	// Absurdly huge sourcePhysicalBytes (100 PiB) must fail even with tiny ciphertext (Pi P1-3).
	if err := checkDiskBudget(dir, art, 100<<50); err == nil {
		t.Fatal("expected huge sourcePhysicalBytes to fail disk budget")
	}
}

func TestParseTOCPG16GroupedBlobsAndExtraDescriptors(t *testing.T) {
	// Real PG 18 pg_restore --list output (OVH-PVE regression): PG 16+ batches
	// large objects into BLOB METADATA and BLOBS entries with OID ranges.
	raw := `;
; Archive created at 2026-12-11 09:50:00 UTC
;     TOC Entries: 12
;
10; 2615 16500 SCHEMA - core postgres
11; 1259 16510 TABLE core customers postgres
12; 0 16510 TABLE DATA core customers postgres
3676; 2613 16618 BLOB METADATA - 16618..16667 postgres
3677; 0 0 BLOBS - 16618..16667 postgres
3719; 0 0 STATISTICS DATA core customers 
3720; 0 0 DATABASE PROPERTIES - v051_complex postgres
3721; 0 0 SECURITY LABEL core TABLE customers postgres
3722; 0 0 PARAMETER ACL - work_mem postgres
3723; 0 0 CONVERSION core my_conv postgres
3724; 0 0 SHELL TYPE core my_shell postgres
`
	p := ParseTOC(raw)
	if !p.Parsed {
		t.Fatalf("expected PG 18 TOC with grouped BLOB METADATA/BLOBS to parse cleanly, got warning: %s", p.ParseWarning)
	}
	if _, ok := p.Tables["core.customers"]; !ok {
		t.Fatalf("missing table core.customers: %v", p.Tables)
	}
	if p.Blobs != 1 {
		t.Fatalf("blobs = %d, want 1 (lower bound for 1 grouped BLOB METADATA/BLOBS batch)", p.Blobs)
	}

	// Single-LO PG 16-19 archive emits BLOB (TableOID=2613) + BLOBS (TableOID=0):
	// must count as 1, never double-counted as 2.
	singleLO := `;
; Archive created at 2026-12-11 15:28:00 UTC
;
10; 2613 16384 BLOB - 16384 postgres
11; 0 0 BLOBS - BLOBS postgres
`
	pSingle := ParseTOC(singleLO)
	if !pSingle.Parsed {
		t.Fatalf("single-LO PG 19 TOC failed to parse: %s", pSingle.ParseWarning)
	}
	if pSingle.Blobs != 1 {
		t.Fatalf("single-LO PG 19 blobs = %d, want 1", pSingle.Blobs)
	}

	// FilterPublicSchemaTOC omits only `SCHEMA - public` while preserving
	// custom schemas and public ACL/COMMENT entries.
	pubTOC := `;
10; 2615 2200 SCHEMA - public pg_database_owner
11; 2615 16400 SCHEMA - billing postgres
12; 0 0 COMMENT - SCHEMA public pg_database_owner
13; 1259 16410 TABLE public orders postgres
`
	pPub := ParseTOC(pubTOC)
	if !pPub.Parsed {
		t.Fatalf("pubTOC parse failed: %s", pPub.ParseWarning)
	}
	fPub, skippedPub := FilterPublicSchemaTOC(pPub, pubTOC)
	if skippedPub != 1 {
		t.Fatalf("skippedPub = %d, want 1", skippedPub)
	}
	if strings.Contains(fPub, "SCHEMA - public") {
		t.Fatalf("SCHEMA - public was not stripped:\n%s", fPub)
	}
	if !strings.Contains(fPub, "SCHEMA - billing") || !strings.Contains(fPub, "COMMENT - SCHEMA public") {
		t.Fatalf("non-public schema or public comment was wrongly stripped:\n%s", fPub)
	}
}

func TestExternalEnvSSLRootCAOnlyForVerifyModes(t *testing.T) {
	// Ensure externalEnv only injects PGSSLROOTCERT for verify-ca / verify-full,
	// never for sslmode=require (where libpq would silently upgrade to verify-ca).
	hasCert := func(env []string) bool {
		for _, kv := range env {
			if strings.HasPrefix(kv, "PGSSLROOTCERT=") {
				return true
			}
		}
		return false
	}
	if hasCert(externalEnv("/tmp", "/tmp/pgpass", "require")) {
		t.Fatal("externalEnv must not inject PGSSLROOTCERT for sslmode=require")
	}
	if hasCert(externalEnv("/tmp", "/tmp/pgpass", "disable")) {
		t.Fatal("externalEnv must not inject PGSSLROOTCERT for sslmode=disable")
	}
}
