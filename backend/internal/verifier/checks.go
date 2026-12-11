package verifier

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxSQLChecks bounds how many custom verification assertions a single
	// database may configure.
	MaxSQLChecks = 20
	// MaxSQLCheckNameRunes bounds assertion names.
	MaxSQLCheckNameRunes = 80
	// MaxSQLCheckSQLLen bounds each assertion's SQL length in bytes.
	MaxSQLCheckSQLLen = 2000
	// sqlChecksTotalBudget caps total wall time spent on all custom SQL checks.
	sqlChecksTotalBudget = 30 * time.Second
	// sqlCheckPerQueryTimeout caps each individual assertion.
	sqlCheckPerQueryTimeout = 6 * time.Second
)

// SQLCheck defines one user-configured read-only SQL verification assertion.
type SQLCheck struct {
	Name   string `json:"name"`
	SQL    string `json:"sql"`
	Expect string `json:"expect"` // "truthy" | "non_empty" | "zero_rows"
}

// SQLCheckResult records the outcome of executing one SQLCheck on the restored
// throwaway PostgreSQL instance.
type SQLCheckResult struct {
	Name       string `json:"name"`
	Expect     string `json:"expect"`
	Passed     bool   `json:"passed"`
	DurationMs int64  `json:"durationMs"`
	Detail     string `json:"detail"`
	Error      string `json:"error,omitempty"`
}

// forbiddenSQLKeywords are blocked outside string literals/identifiers/comments
// as defense-in-depth alongside the NOSUPERUSER read-only execution role.
var forbiddenSQLKeywords = map[string]struct{}{
	"INSERT": {}, "UPDATE": {}, "DELETE": {}, "MERGE": {},
	"CREATE": {}, "ALTER": {}, "DROP": {}, "TRUNCATE": {},
	"GRANT": {}, "REVOKE": {}, "COPY": {}, "DO": {},
	"CALL": {}, "EXECUTE": {}, "PREPARE": {}, "DEALLOCATE": {},
	"SET": {}, "RESET": {}, "VACUUM": {}, "ANALYZE": {},
	"CLUSTER": {}, "REINDEX": {}, "LOCK": {}, "LISTEN": {},
	"NOTIFY": {}, "LOAD": {}, "CHECKPOINT": {}, "DISCARD": {},
	"COMMIT": {}, "ROLLBACK": {}, "BEGIN": {}, "SAVEPOINT": {},
	"PG_READ_FILE": {}, "PG_READ_BINARY_FILE": {}, "PG_LS_DIR": {},
	"PG_STAT_FILE": {}, "PG_SLEEP": {}, "PG_SLEEP_FOR": {}, "PG_SLEEP_UNTIL": {},
	"LO_IMPORT": {}, "LO_EXPORT": {}, "DBLINK": {}, "DBLINK_EXEC": {},
}

// NormalizeAndValidateSQLChecks validates and normalizes a database's custom
// read-only SQL verification checks. Used by both API writes and verifier runs.
func NormalizeAndValidateSQLChecks(in []SQLCheck) ([]SQLCheck, error) {
	if len(in) > MaxSQLChecks {
		return nil, fmt.Errorf("at most %d verification SQL checks are allowed (got %d)", MaxSQLChecks, len(in))
	}
	seenNames := make(map[string]struct{}, len(in))
	out := make([]SQLCheck, 0, len(in))
	for i, raw := range in {
		name := strings.TrimSpace(raw.Name)
		if name == "" {
			return nil, fmt.Errorf("check #%d: name is required", i+1)
		}
		if utf8.RuneCountInString(name) > MaxSQLCheckNameRunes {
			return nil, fmt.Errorf("check %q: name exceeds %d characters", name, MaxSQLCheckNameRunes)
		}
		for _, r := range name {
			if unicode.IsControl(r) {
				return nil, fmt.Errorf("check %q: name must not contain control characters", name)
			}
		}
		key := strings.ToLower(name)
		if _, dup := seenNames[key]; dup {
			return nil, fmt.Errorf("duplicate check name %q", name)
		}
		seenNames[key] = struct{}{}

		expect := strings.TrimSpace(raw.Expect)
		if expect == "" {
			expect = "truthy"
		}
		switch expect {
		case "truthy", "non_empty", "zero_rows":
		default:
			return nil, fmt.Errorf("check %q: expect must be one of truthy, non_empty, zero_rows", name)
		}

		cleanSQL, err := ValidateReadOnlySQL(raw.SQL)
		if err != nil {
			return nil, fmt.Errorf("check %q: %w", name, err)
		}
		out = append(out, SQLCheck{
			Name:   name,
			SQL:    cleanSQL,
			Expect: expect,
		})
	}
	return out, nil
}

// ValidateReadOnlySQL lexically validates a single read-only SELECT/WITH query
// and returns the normalized SQL (without trailing semicolon).
func ValidateReadOnlySQL(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("SQL must not contain NUL bytes")
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("SQL is required")
	}
	if len(s) > MaxSQLCheckSQLLen {
		return "", fmt.Errorf("SQL exceeds maximum length of %d bytes", MaxSQLCheckSQLLen)
	}
	// Strip at most one trailing semicolon before lexical scanning.
	s = strings.TrimRight(s, " \t\r\n")
	if strings.HasSuffix(s, ";") {
		s = strings.TrimRight(s[:len(s)-1], " \t\r\n")
	}
	if s == "" {
		return "", fmt.Errorf("SQL is empty")
	}
	// Reject psql meta-commands (any line starting with backslash).
	for line := range strings.SplitSeq(s, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t\r"), `\`) {
			return "", fmt.Errorf("psql meta-commands (\\...) are not allowed")
		}
	}

	firstKeyword := ""
	parenDepth := 0
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		// Line comment -- ... \n
		if c == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		// Nested block comment /* ... */
		if c == '/' && i+1 < n && s[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if s[i] == '/' && i+1 < n && s[i+1] == '*' {
					depth++
					i += 2
				} else if s[i] == '*' && i+1 < n && s[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			if depth != 0 {
				return "", fmt.Errorf("unterminated /* block comment")
			}
			continue
		}
		// Single-quoted string literal '...' (with '' or E'\'' escapes)
		if c == '\'' {
			i++
			closed := false
			for i < n {
				if s[i] == '\'' {
					if i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", fmt.Errorf("unterminated single-quoted string literal")
			}
			continue
		}
		// Double-quoted identifier "..."
		if c == '"' {
			i++
			closed := false
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", fmt.Errorf("unterminated double-quoted identifier")
			}
			continue
		}
		// Dollar-quoted string $tag$...$tag$
		if c == '$' {
			if tag, endIdx, ok := matchDollarTag(s, i); ok {
				closePos := strings.Index(s[endIdx:], tag)
				if closePos < 0 {
					return "", fmt.Errorf("unterminated dollar-quoted string %s", tag)
				}
				i = endIdx + closePos + len(tag)
				continue
			}
		}
		// Reject backslashes outside quoted strings (e.g. psql meta-commands mid-line).
		if c == '\\' {
			return "", fmt.Errorf("backslash outside string literals is not allowed")
		}
		// Reject statement separator ;
		if c == ';' {
			return "", fmt.Errorf("multiple SQL statements (semicolon) are not allowed")
		}
		if c == '(' {
			parenDepth++
			i++
			continue
		}
		if c == ')' {
			parenDepth--
			if parenDepth < 0 {
				return "", fmt.Errorf("unmatched closing parenthesis")
			}
			i++
			continue
		}
		// Identifier / keyword token
		if isIdentStart(c) {
			start := i
			i++
			for i < n && isIdentPart(s[i]) {
				i++
			}
			word := strings.ToUpper(s[start:i])
			if firstKeyword == "" {
				firstKeyword = word
			}
			if _, banned := forbiddenSQLKeywords[word]; banned {
				return "", fmt.Errorf("keyword or function %s is not permitted in read-only verification checks", word)
			}
			continue
		}
		i++
	}
	if parenDepth != 0 {
		return "", fmt.Errorf("unbalanced parentheses in SQL")
	}
	if firstKeyword != "SELECT" && firstKeyword != "WITH" {
		return "", fmt.Errorf("verification SQL must be a single SELECT or WITH query (got %q)", firstKeyword)
	}
	return s, nil
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func matchDollarTag(s string, start int) (tag string, after int, ok bool) {
	if start >= len(s) || s[start] != '$' {
		return "", 0, false
	}
	j := start + 1
	if j < len(s) && s[j] == '$' {
		return "$$", j + 1, true
	}
	if j >= len(s) || !isIdentStart(s[j]) {
		return "", 0, false
	}
	j++
	for j < len(s) && isIdentPart(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[start : j+1], j + 1, true
	}
	return "", 0, false
}

// hardenRestoredSandbox strips superuser ownership from restored non-system
// objects by reassigning them to NOSUPERUSER role `sb_verify_owner`, then
// provisions unprivileged read-only role `sb_verify_reader` (Pi Review P0-1,
// P1-2, P1-3, P1-7).
//
// Scope note (ADR-004): pg_restore itself runs as `verifier` because creating
// PostgreSQL extensions requires superuser; this sandbox hardens the post-
// restore row-auditing and custom SQL assertion phases so neither row queries
// nor SQL checks can escalate to superuser via restored views, ON SELECT rules,
// or SECURITY DEFINER functions.
func (v *Verifier) hardenRestoredSandbox(ctx context.Context, env []string, sockDir string) error {
	const sqlText = `
DO $sb_harden$
DECLARE
    rec RECORD;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sb_verify_owner') THEN
        CREATE ROLE sb_verify_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT;
    END IF;
    -- Always converge role attributes unconditionally in case a role already existed (Pi P1-2).
    ALTER ROLE sb_verify_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS;

    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sb_verify_reader') THEN
        CREATE ROLE sb_verify_reader LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT BYPASSRLS;
    END IF;
    ALTER ROLE sb_verify_reader LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT BYPASSRLS;
    GRANT pg_read_all_data TO sb_verify_reader;
    ALTER ROLE sb_verify_reader SET default_transaction_read_only = on;

    -- Reassign non-system, non-extension relations (tables, views, matviews,
    -- standalone sequences, foreign tables). Owned sequences (serial/IDENTITY,
    -- deptype 'a'/'i') are transferred automatically when their parent table's
    -- owner changes, so skip them to avoid PostgreSQL rejecting direct ALTER SEQUENCE.
    FOR rec IN
        SELECT c.relkind, n.nspname, c.relname
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        JOIN pg_roles r ON r.oid = c.relowner
        WHERE r.rolsuper
          AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
          AND n.nspname NOT LIKE 'pg_temp_%'
          AND n.nspname NOT LIKE 'pg_toast_temp_%'
          AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
          AND NOT EXISTS (
              SELECT 1 FROM pg_depend d
              WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
          )
          AND (c.relkind <> 'S' OR NOT EXISTS (
              SELECT 1 FROM pg_depend d
              WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i')
          ))
        ORDER BY CASE c.relkind WHEN 'p' THEN 1 WHEN 'r' THEN 2 ELSE 3 END, n.nspname, c.relname
    LOOP
        CASE rec.relkind
            WHEN 'v' THEN
                EXECUTE format('ALTER VIEW %I.%I OWNER TO sb_verify_owner', rec.nspname, rec.relname);
            WHEN 'm' THEN
                EXECUTE format('ALTER MATERIALIZED VIEW %I.%I OWNER TO sb_verify_owner', rec.nspname, rec.relname);
            WHEN 'S' THEN
                EXECUTE format('ALTER SEQUENCE %I.%I OWNER TO sb_verify_owner', rec.nspname, rec.relname);
            WHEN 'f' THEN
                EXECUTE format('ALTER FOREIGN TABLE %I.%I OWNER TO sb_verify_owner', rec.nspname, rec.relname);
            ELSE
                EXECUTE format('ALTER TABLE %I.%I OWNER TO sb_verify_owner', rec.nspname, rec.relname);
        END CASE;
    END LOOP;

    -- Reassign ALL non-system superuser-owned functions, procedures, and aggregates
    -- (including extension-attached members, Pi P1-3) so no restored SECURITY DEFINER
    -- routine remains owned by a superuser.
    FOR rec IN
        SELECT p.prokind, n.nspname, p.proname, pg_get_function_identity_arguments(p.oid) AS args
        FROM pg_proc p
        JOIN pg_namespace n ON n.oid = p.pronamespace
        JOIN pg_roles r ON r.oid = p.proowner
        WHERE r.rolsuper
          AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
          AND n.nspname NOT LIKE 'pg_temp_%'
    LOOP
        CASE rec.prokind
            WHEN 'p' THEN
                EXECUTE format('ALTER PROCEDURE %I.%I(%s) OWNER TO sb_verify_owner', rec.nspname, rec.proname, rec.args);
            WHEN 'a' THEN
                EXECUTE format('ALTER AGGREGATE %I.%I(%s) OWNER TO sb_verify_owner', rec.nspname, rec.proname, rec.args);
            ELSE
                EXECUTE format('ALTER FUNCTION %I.%I(%s) OWNER TO sb_verify_owner', rec.nspname, rec.proname, rec.args);
        END CASE;
    END LOOP;

    -- Grant schema USAGE to sb_verify_reader for all non-system schemas so views/tables are reachable.
    FOR rec IN
        SELECT nspname FROM pg_namespace
        WHERE nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
          AND nspname NOT LIKE 'pg_temp_%'
          AND nspname NOT LIKE 'pg_toast_temp_%'
    LOOP
        EXECUTE format('GRANT USAGE ON SCHEMA %I TO sb_verify_reader', rec.nspname);
    END LOOP;
END
$sb_harden$;
`
	return v.run(ctx, env, "psql",
		"-h", sockDir, "-U", "verifier", "-d", "postgres", "-X", "-q", "-v", "ON_ERROR_STOP=1",
		"-c", sqlText)
}

// runSQLChecks executes user-configured read-only SQL assertions inside the
// hardened sandbox role `sb_verify_reader` (provisioned by hardenRestoredSandbox)
// with an explicit READ ONLY transaction and bounded total wall-time budget.
func (v *Verifier) runSQLChecks(ctx context.Context, env []string, sockDir string, rawChecks []SQLCheck) ([]SQLCheckResult, error) {
	checks, err := NormalizeAndValidateSQLChecks(rawChecks)
	if err != nil {
		return nil, fmt.Errorf("invalid verification SQL checks: %w", err)
	}
	if len(checks) == 0 {
		return nil, nil
	}

	phaseCtx, phaseCancel := context.WithTimeout(ctx, sqlChecksTotalBudget)
	defer phaseCancel()

	results := make([]SQLCheckResult, 0, len(checks))
	for _, chk := range checks {
		t0 := time.Now()
		qCtx, qCancel := context.WithTimeout(phaseCtx, sqlCheckPerQueryTimeout)
		// Wrap user query with explicit newlines so a trailing `-- comment`
		// inside chk.SQL can never comment out the closing `)` (Pi Review P2-9).
		// Execute inside an explicit READ ONLY transaction with locked search_path
		// and server-side statement/lock timeouts (Pi Review P1-7).
		wrapped := "BEGIN TRANSACTION READ ONLY;\n" +
			"SET LOCAL search_path = pg_catalog, public;\n" +
			"SET LOCAL statement_timeout = '5s';\n" +
			"SET LOCAL lock_timeout = '2s';\n" +
			"SELECT * FROM (\n" + chk.SQL + "\n) AS _sb_chk LIMIT 2;\n" +
			"ROLLBACK;"
		out, err := v.runOutput(qCtx, env, "psql",
			"-h", sockDir, "-U", "sb_verify_reader", "-d", "postgres",
			"-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1",
			"-c", wrapped)
		qCancel()

		res := SQLCheckResult{
			Name:       chk.Name,
			Expect:     chk.Expect,
			DurationMs: time.Since(t0).Milliseconds(),
		}
		if err != nil {
			res.Passed = false
			res.Error = truncateCheckMsg(err.Error(), 300)
			res.Detail = "query error"
			results = append(results, res)
			continue
		}
		evaluateSQLCheckOutput(out, chk.Expect, &res)
		results = append(results, res)
	}
	return results, nil
}

func evaluateSQLCheckOutput(out, expect string, res *SQLCheckResult) {
	var rows []string
	if out != "" {
		for line := range strings.SplitSeq(out, "\n") {
			rows = append(rows, strings.TrimRight(line, "\r"))
		}
	}
	switch expect {
	case "zero_rows":
		if len(rows) == 0 {
			res.Passed = true
			res.Detail = "0 rows returned"
		} else {
			res.Passed = false
			res.Detail = fmt.Sprintf("expected 0 rows, got >= %d", len(rows))
		}
	case "non_empty":
		if len(rows) > 0 {
			res.Passed = true
			res.Detail = fmt.Sprintf("returned >= %d row(s)", len(rows))
		} else {
			res.Passed = false
			res.Detail = "expected >= 1 row, got 0"
		}
	default: // "truthy"
		if len(rows) != 1 {
			res.Passed = false
			res.Detail = fmt.Sprintf("expected 1 row, got %d", len(rows))
			return
		}
		cols := strings.Split(rows[0], "\x1f")
		if len(cols) != 1 {
			res.Passed = false
			res.Detail = fmt.Sprintf("expected 1 column, got %d", len(cols))
			return
		}
		val := strings.TrimSpace(cols[0])
		if isTruthyScalar(val) {
			res.Passed = true
			res.Detail = fmt.Sprintf("1 row (%s)", truncateCheckMsg(val, 40))
		} else {
			res.Passed = false
			res.Detail = fmt.Sprintf("expected truthy value, got %q", truncateCheckMsg(val, 40))
		}
	}
}

func isTruthyScalar(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "t", "true", "yes", "on":
		return true
	case "", "f", "false", "no", "off", "null":
		return false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n > 0
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f > 0
	}
	return false
}

func truncateCheckMsg(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			b.WriteString("…")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
