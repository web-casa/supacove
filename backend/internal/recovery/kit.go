// Package recovery generates self-contained recovery kits: restore.sh
// scripts with fixed templates and platform-aware guidance, plus manifest-
// derived checksums. Scripts use fixed templates with safe parameter
// passing — user data never enters shell command construction, and every
// free-text field is sanitized to a safe charset before it reaches the
// template (phase-5 review: metadata must never be able to break out of a
// comment or quoted string).
package recovery

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	platformpkg "github.com/web-casa/supacove/backend/internal/platform"
)

// KitInput carries everything needed to generate a recovery kit.
// Recipient MUST come from the backup's own manifest (m.Archive.Encryption.Recipient),
// never from the instance's current global recipient setting.
type KitInput struct {
	BackupUUID                string
	Platform                  platformpkg.Platform
	ArtifactFileName          string
	ArchiveFormat             string // "custom" | "directory_tar"
	RestoreJobs               int    // default parallel pg_restore jobs (1..8)
	SelectionRule             string // sanitized selection summary for script header
	GlobalsFileName           string // optional companion globals file name
	GlobalsSHA256             string // optional SHA-256 of companion globals ciphertext
	GlobalsIncludesPasswords  bool   // true when pg_dumpall exported role password hashes
	SourceHost                string // sanitized source host for globals confirmation banner
	SHA256                    string
	KeyID                     string
	Recipient                 string
	MinRestoreMajor           int
	MinTargetMajor            int
	Compression               string
	StandardConformingStrings string
	ClientMajor               int
}

// sanitizeMeta reduces a template field to a fixed safe charset. All fields
// are system-generated today (job-N, hex fingerprints); the filter is a
// structural guarantee for any future caller that passes user-adjacent data.
func sanitizeMeta(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	out := b.String()
	if len(out) > 100 {
		out = out[:100]
	}
	if out == "" {
		out = "unknown"
	}
	return out
}

func sanitizeCompression(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == ':', r == ',', r == '=', r == '/', r == ' ', r == '(', r == ')':
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > 80 {
		out = out[:80]
	}
	if out == "" {
		return "unknown"
	}
	return out
}

// sanitizeRuleText strips newlines, control chars, and shell-significant chars
// so Selection.Rule can never break out of a header comment (Pi Review P1-8).
func sanitizeRuleText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == ':', r == ',', r == ';', r == ' ', r == '(', r == ')':
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}

// restoreScriptTemplate generates a POSIX sh restore script.
//
// Safety properties (phase-5 review P1-01/02/03):
//   - NO line continuations anywhere: every command is a single line, so a
//     raw-string backslash can never turn an argument into a separate
//     command (P1-01 was exactly that failure).
//   - All work happens in an exclusive mktemp -d directory (0700); the
//     plaintext dump lives there at 0600 (umask 077) and the trap removes
//     ONLY that directory, on EXIT plus INT/TERM/HUP.
//   - The target conninfo must NOT carry an inline password (argv is
//     world-readable via ps); the password goes through the PGPASSWORD
//     environment variable, which libpq reads without any argv exposure.
//   - Pre-flight: tool presence, ciphertext existence, SHA-256 of the
//     ciphertext (error detection — not a signature), and target-emptiness
//     (a generic restore refuses non-empty targets; override only via
//     SUPACOVE_ALLOW_NONEMPTY=1 — the pre-rename SUPABACKUP_ALLOW_NONEMPTY
//     still works during the rename transition (remove two tagged releases
//     after the rename ships, docs/rename-supabackup-to-supacove-plan.md
//     §4.4 — file the removal issue when the first post-rename tag ships)
//     — that path is NOT covered by the automated drill).
//   - The final psql count check is error-checked: a failed verification
//     exits non-zero with a PARTIAL-WRITE warning; nothing is swallowed.
//
// Profiles. A kit carries both restore paths and a default chosen at
// generation time (%[7]s); SUPACOVE_PROFILE overrides it at run time (the
// pre-rename SUPABACKUP_PROFILE still works as a fallback; remove that
// fallback two tagged releases after the rename ships — see
// docs/rename-supabackup-to-supacove-plan.md §4.4 (file the removal issue
// when the first post-rename tag ships).
//   - generic: the archive is restored as is.
//   - supabase: a full Supabase archive never restores cleanly as is (drill
//     of 2026-10-08, supabase/postgres 15.8), so this path checks up front
//     what such a restore needs — a superuser, and every extension of the
//     archive installable on the target — and restores from an edited
//     table of contents that leaves out the entries known to fail there.
//     pg_restore still runs with --exit-on-error: anything unexpected stops
//     the restore.
const restoreScriptTemplate = `#!/bin/sh
# ============================================================
# supacove recovery kit
# Backup UUID: %[1]s
# Key ID:      %[2]s
# Encryption:  %[8]s
# SHA-256:     %[3]s
# ============================================================
# HOW TO RUN
#   sh restore.sh '<target_conninfo>' /path/to/%[4]s
#   PGPASSWORD='<password>' must be exported for the target.
# Required tools: age, pg_restore, psql, sha256sum (or shasum).
%[5]sset -eu
umask 077

# Restore profile: "generic" or "supabase". This kit defaults to the one
# matching the backed-up database; SUPACOVE_PROFILE overrides it (the
# pre-rename SUPABACKUP_PROFILE is still honored).
PROFILE="${SUPACOVE_PROFILE:-${SUPABACKUP_PROFILE:-%[7]s}}"
case "$PROFILE" in
  generic|supabase) : ;;
  *) echo "ERROR: SUPACOVE_PROFILE must be 'generic' or 'supabase'." >&2; exit 2 ;;
esac

usage() {
  echo "Usage: sh restore.sh <target_conninfo_without_password> <encrypted_file> [globals_file]" >&2
  echo "Export the password via PGPASSWORD; never inline it in the connection string." >&2
  echo "Optional: SUPACOVE_APPLY_GLOBALS=1 with [globals_file] to apply cluster roles/tablespaces." >&2
  exit 2
}

TARGET_URL="${1:-}"
ENCRYPTED_FILE="${2:-}"
GLOBALS_FILE="${3:-}"
[ -n "$TARGET_URL" ] || usage
[ -n "$ENCRYPTED_FILE" ] || usage
AGE_IDENTITY_FILE="${AGE_IDENTITY_FILE:?Set AGE_IDENTITY_FILE to the offline age identity file}"
RESTORE_JOBS="${SUPACOVE_RESTORE_JOBS:-%[11]s}"
case "$RESTORE_JOBS" in
  [1-8]) : ;;
  *) echo "ERROR: SUPACOVE_RESTORE_JOBS must be an integer between 1 and 8." >&2; exit 2 ;;
esac

case "$TARGET_URL" in
  *%%*)
    echo "ERROR: percent-escaped characters are not accepted in the connection string." >&2
    echo "libpq decodes URI escapes (e.g. ?%%70assword=... is a password field), so an" >&2
    echo "encoded password would end up in the tool argv (readable via ps). Pass the" >&2
    echo "password via PGPASSWORD and use a plain, password-free connection string." >&2
    exit 2 ;;
esac
case "$TARGET_URL" in
  *://*)
    case "$TARGET_URL" in
      *://*:*@*)
        echo "ERROR: the connection URI appears to contain an inline password." >&2
        echo "Passwords in argv are readable by every local user via ps. Use:" >&2
        echo "  PGPASSWORD='...' sh restore.sh <uri_without_password> <file>" >&2
        exit 2 ;;
    esac
    # URI query parameters are restricted to a TLS/timeout allowlist: libpq
    # decodes percent-escapes in parameter NAMES too, so an allowlist over the
    # raw (undecoded) key closes the encoded-password bypass.
    QUERY="${TARGET_URL#*\?}"
    if [ "$QUERY" != "$TARGET_URL" ]; then
      REST="$QUERY"
      while [ -n "$REST" ]; do
        PAIR="${REST%%%%&*}"
        case "$REST" in
          *"&"*) REST="${REST#*&}" ;;
          *) REST="" ;;
        esac
        KEY="${PAIR%%%%=*}"
        case "$KEY" in
          sslmode|sslcert|sslkey|sslrootcert|sslnegotiation|channel_binding|target_session_attrs|connect_timeout|application_name) : ;;
          *) echo "ERROR: unsupported connection parameter '$KEY'. Only TLS/timeout parameters" >&2
             echo "are accepted here; pass credentials via PGPASSWORD, never in the URI." >&2
             exit 2 ;;
        esac
      done
    fi ;;
  *)
    # libpq keyword=value conninfo: fail closed on quotes/backslashes (use a
    # postgresql:// URI for unusual names) and validate every keyword against
    # a strict allowlist so inline passwords, spaced 'password = ...', and
    # passfile/options/service parameters cannot slip through while legitimate
    # values like host=my-password remain accepted.
    case "$TARGET_URL" in
      *"'"*|*'"'*|*'\\'*)
        echo "ERROR: quoted or backslash-escaped libpq conninfo strings are not accepted." >&2
        echo "Use a plain postgresql:// URI (without password) and pass credentials via PGPASSWORD." >&2
        exit 2 ;;
    esac
    # Normalize spaces around '=' via POSIX tr/sed-free token walk: parse tokens.
    KV_REM="$TARGET_URL"
    EXPECT_VAL=0
    PENDING_KEY=""
    while [ -n "$KV_REM" ]; do
      # Trim leading spaces/tabs.
      while :; do
        case "$KV_REM" in
          " "*) KV_REM="${KV_REM# }" ;;
          "	"*) KV_REM="${KV_REM#	}" ;;
          *) break ;;
        esac
      done
      [ -n "$KV_REM" ] || break
      # Extract next whitespace-delimited token.
      TOK="$KV_REM"
      case "$KV_REM" in
        *" "*) TOK="${KV_REM%%%% *}" ;;
      esac
      case "$TOK" in
        *"	"*) TOK="${TOK%%%%	*}" ;;
      esac
      KV_REM="${KV_REM#"$TOK"}"
      if [ "$EXPECT_VAL" = "1" ]; then
        if [ "$TOK" = "=" ]; then
          continue
        fi
        EXPECT_VAL=0
        PENDING_KEY=""
        continue
      fi
      case "$TOK" in
        *=*)
          K="${TOK%%%%=*}"
          V="${TOK#*=}"
          if [ -z "$V" ]; then
            EXPECT_VAL=1
            PENDING_KEY="$K"
          fi ;;
        *)
          K="$TOK"
          EXPECT_VAL=1
          PENDING_KEY="$K" ;;
      esac
      case "$K" in
        [Hh][Oo][Ss][Tt]|[Hh][Oo][Ss][Tt][Aa][Dd][Dd][Rr]|[Pp][Oo][Rr][Tt]|[Dd][Bb][Nn][Aa][Mm][Ee]|[Uu][Ss][Ee][Rr]|[Ss][Ss][Ll][Mm][Oo][Dd][Ee]|[Ss][Ss][Ll][Cc][Ee][Rr][Tt]|[Ss][Ss][Ll][Kk][Ee][Yy]|[Ss][Ss][Ll][Rr][Oo][Oo][Tt][Cc][Ee][Rr][Tt]|[Ss][Ss][Ll][Nn][Ee][Gg][Oo][Tt][Ii][Aa][Tt][Ii][Oo][Nn]|[Cc][Hh][Aa][Nn][Nn][Ee][Ll]_[Bb][Ii][Nn][Dd][Ii][Nn][Gg]|[Tt][Aa][Rr][Gg][Ee][Tt]_[Ss][Ee][Ss][Ss][Ii][Oo][Nn]_[Aa][Tt][Tt][Rr][Ss]|[Cc][Oo][Nn][Nn][Ee][Cc][Tt]_[Tt][Ii][Mm][Ee][Oo][Uu][Tt]|[Aa][Pp][Pp][Ll][Ii][Cc][Aa][Tt][Ii][Oo][Nn]_[Nn][Aa][Mm][Ee]) : ;;
        [Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd])
          echo "ERROR: the connection string appears to contain an inline password." >&2
          echo "Pass credentials via PGPASSWORD, never in the connection string." >&2
          exit 2 ;;
        *)
          echo "ERROR: unsupported connection parameter '$K'. Only host/port/dbname/user" >&2
          echo "and TLS/timeout parameters are accepted; pass credentials via PGPASSWORD." >&2
          exit 2 ;;
      esac
    done
    if [ "$EXPECT_VAL" = "1" ] && [ -n "$PENDING_KEY" ]; then
      echo "ERROR: malformed connection string (missing value for '$PENDING_KEY')." >&2
      exit 2
    fi ;;
esac
case "$AGE_IDENTITY_FILE" in
  /*) : ;;
  *) echo "ERROR: AGE_IDENTITY_FILE must be an absolute path." >&2; exit 2 ;;
esac

for tool in %[12]s; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "ERROR: required tool not found: $tool" >&2
    exit 3
  fi
done
%[9]s

if [ ! -f "$ENCRYPTED_FILE" ]; then
  echo "ERROR: encrypted backup file not found: $ENCRYPTED_FILE" >&2
  exit 1
fi

calc_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum < "$1" 2>/dev/null | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 < "$1" 2>/dev/null | cut -d' ' -f1
  else
    return 3
  fi
}

HASH_HEX=$(calc_sha256 "$ENCRYPTED_FILE") || {
  echo "ERROR: no sha256 tool available (need sha256sum or shasum)." >&2
  exit 3
}
if [ "$HASH_HEX" != "%[3]s" ]; then
  echo "ERROR: ciphertext SHA-256 mismatch (want %[3]s, got $HASH_HEX)." >&2
  echo "The encrypted file is not the backup this kit was generated for." >&2
  exit 1
fi

WORK_BASE="${SUPACOVE_WORKDIR:-${TMPDIR:-/tmp}}"
WORK_DIR=$(mktemp -d "$WORK_BASE/supacove-restore.XXXXXX") || exit 3
chmod 700 "$WORK_DIR"
DUMP_FILE="$WORK_DIR/plaintext.dump"
cleanup() { rm -rf "$WORK_DIR"; }
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

echo "[1/4] Checking target..."
PRE_TABLES=$(psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT count(*) FROM pg_tables WHERE schemaname NOT IN (%[16]s)") || {
  echo "ERROR: could not read the target database state (connection or permission problem)." >&2
  exit 1
}
case "$PRE_TABLES" in
  ''|*[!0-9]*)
    echo "ERROR: could not read the target database state (non-numeric table count)." >&2
    exit 1 ;;
esac
if [ "$PRE_TABLES" != "0" ] && [ "${SUPACOVE_ALLOW_NONEMPTY:-${SUPABACKUP_ALLOW_NONEMPTY:-0}}" != "1" ]; then
  echo "ERROR: target database is NOT empty ($PRE_TABLES user tables)." >&2
  echo "A failed restore into a non-empty target can leave it PARTIALLY written." >&2
  echo "Restore into an empty database, or set SUPACOVE_ALLOW_NONEMPTY=1" >&2
  echo "if you accept that risk (e.g. platform projects with managed schemas)." >&2
  exit 1
fi

if [ "$PROFILE" = "supabase" ]; then
  IS_SUPER=$(psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT rolsuper FROM pg_roles WHERE rolname = current_user") || {
    echo "ERROR: could not read the role of the target connection." >&2
    exit 1
  }
  if [ "$IS_SUPER" != "t" ]; then
    echo "ERROR: the supabase profile needs a SUPERUSER connection to the target." >&2
    echo "The archive holds rows for tables owned by Supabase's extensions (the" >&2
    echo "vault, for one), which an ordinary role cannot write. On the" >&2
    echo "supabase/postgres image connect as supabase_admin." >&2
    exit 1
  fi
fi
%[10]s
%[13]s

echo "[2/4] Decrypting..."
%[14]s

echo "[3/4] Restoring..."
if [ "$PROFILE" = "supabase" ]; then
  TOC_FILE="$WORK_DIR/toc.list"
  USE_FILE="$WORK_DIR/use.list"
  pg_restore --list "$DUMP_FILE" > "$TOC_FILE" || {
    echo "ERROR: could not read the archive's table of contents." >&2
    exit 1
  }
  AVAILABLE=$(psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT name FROM pg_available_extensions") || {
    echo "ERROR: could not list the extensions available on the target." >&2
    exit 1
  }
  NL='
'
  # The one function Supabase creates through an event trigger when
  # pg_graphql is installed. A plain archive holds the GRANT on it but not
  # the function, so that grant has nothing to attach to.
  GQL_SIG='graphql("operationName" text, query text, variables jsonb, extensions jsonb)'
  # A table-of-contents record is "<id>; <n> <n> <TYPE...> <names...>".
  # Object names are data from the backed-up database, so nothing is ever
  # matched inside a line: toc_record strips the numeric prefix and what is
  # compared is the START of the record, which is the type pg_restore wrote.
  toc_record() {
    RECORD=""
    T_ID="${1%%%%;*}"
    case "$T_ID" in ''|*[!0-9]*) return 1 ;; esac
    T_REST="${1#*; }"
    T_A="${T_REST%%%% *}"
    T_REST="${T_REST#* }"
    T_B="${T_REST%%%% *}"
    case "$T_A" in ''|*[!0-9]*) return 1 ;; esac
    case "$T_B" in ''|*[!0-9]*) return 1 ;; esac
    RECORD="${T_REST#* }"
  }
  # First pass: is that function itself in the archive? Then its grant is
  # an ordinary one and stays.
  HAS_GQL_FN=0
  while IFS= read -r LINE || [ -n "$LINE" ]; do
    toc_record "$LINE" || continue
    case "$RECORD" in
      "FUNCTION graphql_public $GQL_SIG "*) HAS_GQL_FN=1 ;;
    esac
  done < "$TOC_FILE"
  MISSING=""
  SKIPPED=0
  while IFS= read -r LINE || [ -n "$LINE" ]; do
    if toc_record "$LINE"; then
      case "$RECORD" in
        "ACL graphql_public FUNCTION $GQL_SIG "*)
          if [ "$HAS_GQL_FN" = "0" ]; then
            SKIPPED=$((SKIPPED + 1))
            continue
          fi ;;
        "EXTENSION - "*)
          EXT="${RECORD#EXTENSION - }"
          EXT="${EXT%%%% *}"
          EXT_FOUND=0
          AV_REM="$AVAILABLE"
          while [ -n "$AV_REM" ]; do
            case "$AV_REM" in
              *"$NL"*)
                AV_ITEM="${AV_REM%%%%"$NL"*}"
                AV_REM="${AV_REM#*"$NL"}" ;;
              *)
                AV_ITEM="$AV_REM"
                AV_REM="" ;;
            esac
            if [ "$AV_ITEM" = "$EXT" ]; then
              EXT_FOUND=1
              break
            fi
          done
          if [ "$EXT_FOUND" = "0" ]; then
            MISSING="$MISSING $EXT"
          fi ;;
      esac
    fi
    printf '%%s\n' "$LINE"
  done < "$TOC_FILE" > "$USE_FILE"
  if [ -n "$MISSING" ]; then
    echo "ERROR: the target server cannot install these extensions of the archive:$MISSING" >&2
    echo "Nothing was written. Restore onto a server that has them — the" >&2
    echo "supabase/postgres image ships Supabase's own — or install them first." >&2
    exit 1
  fi
  # Hosted Supabase projects grant privileges on schema realtime to
  # supabase_realtime_admin, a platform role absent from stock supabase/postgres
  # Docker images. Ensure it exists (NOLOGIN) so pg_restore --exit-on-error does
  # not fail on the realtime schema ACL.
  psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -q -c "DO \$\$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'supabase_realtime_admin') THEN CREATE ROLE supabase_realtime_admin NOLOGIN; END IF; END \$\$;" || {
    echo "ERROR: could not ensure hosted Supabase role supabase_realtime_admin on target." >&2
    exit 1
  }
  echo "Supabase profile: $SKIPPED archive entries left out (the grant on graphql_public.graphql, a function Supabase creates itself)."
  if [ "${SUPACOVE_APPLY_TABLESPACES:-0}" = "1" ]; then
    if ! pg_restore %[15]s--dbname="$TARGET_URL" --exit-on-error --no-owner --use-list="$USE_FILE" "$DUMP_FILE"; then
      echo "ERROR: pg_restore failed. The target may be PARTIALLY written;" >&2
      echo "drop the database and start from an empty target before retrying." >&2
      exit 1
    fi
  else
    if ! pg_restore %[15]s--dbname="$TARGET_URL" --exit-on-error --no-owner --use-list="$USE_FILE" --no-tablespaces "$DUMP_FILE"; then
      echo "ERROR: pg_restore failed. The target may be PARTIALLY written;" >&2
      echo "drop the database and start from an empty target before retrying." >&2
      exit 1
    fi
  fi
else
  if ! pg_restore --list "$DUMP_FILE" >/dev/null; then
    echo "ERROR: could not read the archive's table of contents; target was NOT modified." >&2
    exit 1
  fi
  if [ "$RESTORE_JOBS" -gt 1 ]; then
    if [ "${SUPACOVE_APPLY_TABLESPACES:-0}" = "1" ]; then
      if ! pg_restore %[15]s--jobs="$RESTORE_JOBS" --dbname="$TARGET_URL" --exit-on-error --no-owner "$DUMP_FILE"; then
        echo "ERROR: pg_restore failed. The target may be PARTIALLY written;" >&2
        echo "drop the database and start from an empty target before retrying." >&2
        exit 1
      fi
    else
      if ! pg_restore %[15]s--jobs="$RESTORE_JOBS" --dbname="$TARGET_URL" --exit-on-error --no-owner --no-tablespaces "$DUMP_FILE"; then
        echo "ERROR: pg_restore failed. The target may be PARTIALLY written;" >&2
        echo "drop the database and start from an empty target before retrying." >&2
        exit 1
      fi
    fi
  else
    if [ "${SUPACOVE_APPLY_TABLESPACES:-0}" = "1" ]; then
      if ! pg_restore %[15]s--dbname="$TARGET_URL" --exit-on-error --no-owner "$DUMP_FILE"; then
        echo "ERROR: pg_restore failed. The target may be PARTIALLY written;" >&2
        echo "drop the database and start from an empty target before retrying." >&2
        exit 1
      fi
    else
      if ! pg_restore %[15]s--dbname="$TARGET_URL" --exit-on-error --no-owner --no-tablespaces "$DUMP_FILE"; then
        echo "ERROR: pg_restore failed. The target may be PARTIALLY written;" >&2
        echo "drop the database and start from an empty target before retrying." >&2
        exit 1
      fi
    fi
  fi
fi

echo "[4/4] Verifying restored object count..."
POST_TABLES=$(psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT count(*) FROM pg_tables WHERE schemaname NOT IN (%[16]s)") || {
  echo "ERROR: could not verify the restored tables. The target may be PARTIALLY written." >&2
  exit 1
}
echo "Restored $POST_TABLES user tables."
%[6]s
echo "Done. Decrypted plaintext was removed with the temporary directory."
`

// tablesCheckFor builds the manifest cross-check emitted after the count.
// expectedTables < 0 (unknown — older manifests) checks only that the count
// query succeeded and the result is numeric; no comparison is emitted.
func tablesCheckFor(expectedTables int64) string {
	parse := `case "$POST_TABLES" in
  ''|*[!0-9]*)
    echo "ERROR: table count query returned a non-numeric result; treat the restore as unverified." >&2
    exit 1 ;;
esac`
	if expectedTables < 0 {
		return parse
	}
	want := strconv.FormatInt(expectedTables, 10)
	return parse + `
if [ "$PRE_TABLES" = "0" ]; then
  if [ "$POST_TABLES" != "` + want + `" ]; then
    echo "ERROR: expected ` + want + ` user tables (per the manifest), got $POST_TABLES." >&2
    echo "The restore completed without SQL errors but the object set does not match; treat the backup as suspect." >&2
    exit 1
  fi
else
  ADDED_TABLES=$((POST_TABLES - PRE_TABLES))
  if [ "$ADDED_TABLES" != "` + want + `" ]; then
    echo "ERROR: expected ` + want + ` restored user tables (pre=$PRE_TABLES, post=$POST_TABLES, delta=$ADDED_TABLES)." >&2
    echo "The restore completed without SQL errors into a non-empty target, but the table delta does not match the manifest." >&2
    exit 1
  fi
fi`
}

// pqAgeVersionCheck is a pure-POSIX, single-line-command (no backslash
// continuations, no external grep/tr/awk) check emitted for ML-KEM-768 +
// X25519 hybrid archives. It fails fast with exit 3 on stable versions below
// 1.3.0 (including 1.3.0 prereleases such as 1.3.0-rc.1) and warns on
// unparseable version strings (such as "(devel)") before attempting decryption.
const pqAgeVersionCheck = `
AGE_RAW=$(age --version 2>/dev/null) || AGE_RAW=""
AGE_TOK=""
for _tok in $AGE_RAW; do
  case "$_tok" in
    v[0-9]*.*|[0-9]*.*) AGE_TOK="$_tok"; break ;;
  esac
done
AGE_VER="${AGE_TOK#v}"
if [ -n "$AGE_VER" ]; then
  AGE_BASE="${AGE_VER%%+*}"
  AGE_PRE=""
  case "$AGE_BASE" in
    *-*) AGE_PRE="${AGE_BASE#*-}"; AGE_BASE="${AGE_BASE%%-*}" ;;
  esac
  AGE_MAJ="${AGE_BASE%%.*}"
  AGE_REST="${AGE_BASE#*.}"
  AGE_MIN="${AGE_REST%%.*}"
  AGE_PATCH="0"
  case "$AGE_REST" in
    *.*) AGE_PATCH="${AGE_REST#*.}"; AGE_PATCH="${AGE_PATCH%%.*}" ;;
  esac
  case "$AGE_MAJ:$AGE_MIN:$AGE_PATCH" in
    *[!0-9:]*|:*|*:*:|*::*)
      echo "WARNING: could not parse age version '$AGE_RAW'; proceeding, but post-quantum hybrid archives require age >= 1.3.0." >&2 ;;
    *)
      AGE_TOO_OLD=0
      if [ "$AGE_MAJ" -lt 1 ]; then
        AGE_TOO_OLD=1
      elif [ "$AGE_MAJ" -eq 1 ] && [ "$AGE_MIN" -lt 3 ]; then
        AGE_TOO_OLD=1
      elif [ "$AGE_MAJ" -eq 1 ] && [ "$AGE_MIN" -eq 3 ] && [ "$AGE_PATCH" -eq 0 ] && [ -n "$AGE_PRE" ]; then
        AGE_TOO_OLD=1
      fi
      if [ "$AGE_TOO_OLD" = "1" ]; then
        echo "ERROR: this backup uses ML-KEM-768 + X25519 post-quantum hybrid encryption, which requires stable age >= 1.3.0 (found: $AGE_TOK)." >&2
        echo "Upgrade age from https://github.com/FiloSottile/age/releases and retry." >&2
        exit 3
      fi ;;
  esac
else
  echo "WARNING: could not determine age version (output: '$AGE_RAW'); proceeding, but post-quantum hybrid archives require age >= 1.3.0." >&2
fi`

func encryptionFor(recipient string) (header string, versionCheck string) {
	switch agekey.Algorithm(recipient) {
	case agekey.AlgorithmHybrid:
		return "ML-KEM-768 + X25519 (post-quantum hybrid; requires age >= 1.3.0)", pqAgeVersionCheck
	case agekey.AlgorithmClassic:
		return "X25519 (classic; requires age >= 1.0)", ""
	default:
		return "unknown (manifest omitted recipient; if post-quantum, requires age >= 1.3.0)", ""
	}
}

func pgToolChecksFor(in KitInput) string {
	var b strings.Builder
	if in.MinRestoreMajor > 0 {
		minStr := strconv.Itoa(in.MinRestoreMajor)
		b.WriteString(`
PGR_RAW=$(pg_restore --version 2>/dev/null) || PGR_RAW=""
PGR_MAJ=""
for _tok in $PGR_RAW; do
  case "$_tok" in
    [0-9]*.[0-9]*|[0-9]*beta*|[0-9]*rc*) PGR_MAJ="${_tok%%[!0-9]*}"; break ;;
  esac
done
case "$PGR_MAJ" in
  ''|*[!0-9]*)
    echo "WARNING: could not parse pg_restore version '$PGR_RAW'; proceeding, but this archive requires pg_restore >= ` + minStr + `." >&2 ;;
  *)
    if [ "$PGR_MAJ" -lt ` + minStr + ` ]; then
      echo "ERROR: this backup requires pg_restore >= ` + minStr + ` (found major $PGR_MAJ from '$PGR_RAW')." >&2
      echo "Upgrade postgresql-client to ` + minStr + ` or newer and retry." >&2
      exit 3
    fi ;;
esac`)
	}
	return b.String()
}

func targetCompatChecksFor(in KitInput) string {
	minTarget := in.MinTargetMajor
	if minTarget <= 0 && in.MinRestoreMajor > 0 {
		minTarget = in.MinRestoreMajor
	}
	checkSCS := strings.EqualFold(strings.TrimSpace(in.StandardConformingStrings), "off") && in.ClientMajor > 0 && in.ClientMajor < 19
	if minTarget <= 0 && !checkSCS {
		return ""
	}
	var b strings.Builder
	b.WriteString(`
TARGET_VER_NUM=$(psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT current_setting('server_version_num')::int") || {
  echo "ERROR: could not read the target PostgreSQL version." >&2
  exit 1
}
case "$TARGET_VER_NUM" in
  ''|*[!0-9]*) ;;
  *)`)
	if minTarget > 0 {
		minVerNum := strconv.Itoa(minTarget * 10000)
		minStr := strconv.Itoa(minTarget)
		b.WriteString(`
    if [ "$TARGET_VER_NUM" -lt ` + minVerNum + ` ]; then
      echo "ERROR: this archive requires target PostgreSQL >= ` + minStr + ` (target server_version_num=$TARGET_VER_NUM). Target was NOT modified." >&2
      exit 3
    fi`)
	}
	if checkSCS {
		b.WriteString(`
    if [ "$TARGET_VER_NUM" -ge 190000 ]; then
      echo "ERROR: target PostgreSQL is >= 19 (server_version_num=$TARGET_VER_NUM), which permanently enforces standard_conforming_strings=on." >&2
      echo "This archive was dumped by pg_dump ` + strconv.Itoa(in.ClientMajor) + ` from a source with standard_conforming_strings=off." >&2
      echo "Re-dump the source with pg_dump >= 19 or restore into PostgreSQL <= 18 first." >&2
      exit 3
    fi`)
	}
	b.WriteString(` ;;
esac`)
	return b.String()
}

// GenerateRestoreScript returns a self-contained restore.sh script. The
// manifest table count is unknown here; prefer GenerateRestoreScriptWithTables.
func GenerateRestoreScript(in KitInput) string {
	return GenerateRestoreScriptWithTables(in, -1)
}

// GenerateRestoreScriptWithTables embeds the expected user-table count from
// the manifest so the script can cross-check the restore result.
func GenerateRestoreScriptWithTables(in KitInput, expectedTables int64) string {
	notes := platformpkg.RecoveryNotes(in.Platform)
	var noteLines strings.Builder
	for _, n := range notes {
		noteLines.WriteString("# ")
		noteLines.WriteString(n)
		noteLines.WriteString("\n")
	}
	if expectedTables >= 0 {
		noteLines.WriteString("# Expected user tables at dump time: ")
		noteLines.WriteString(strconv.FormatInt(expectedTables, 10))
		noteLines.WriteString(" (the script cross-checks the restore result).\n")
	}
	if in.MinRestoreMajor > 0 {
		noteLines.WriteString("# Minimum pg_restore major: ")
		noteLines.WriteString(strconv.Itoa(in.MinRestoreMajor))
		noteLines.WriteString("\n")
	}
	minTarget := in.MinTargetMajor
	if minTarget <= 0 {
		minTarget = in.MinRestoreMajor
	}
	if minTarget > 0 {
		noteLines.WriteString("# Minimum target PostgreSQL major: ")
		noteLines.WriteString(strconv.Itoa(minTarget))
		noteLines.WriteString("\n")
	}
	if comp := strings.TrimSpace(in.Compression); comp != "" {
		noteLines.WriteString("# Archive compression: ")
		noteLines.WriteString(sanitizeCompression(comp))
		noteLines.WriteString("\n")
	}
	if in.ArchiveFormat == "directory_tar" {
		noteLines.WriteString("# Archive format: directory_tar (pg_dump -Fd packed as tar+age)\n")
	}
	if rule := sanitizeRuleText(in.SelectionRule); rule != "" {
		noteLines.WriteString("# Selection: ")
		noteLines.WriteString(rule)
		noteLines.WriteString("\n")
	}
	if in.GlobalsFileName != "" {
		noteLines.WriteString("# Companion globals: ")
		noteLines.WriteString(sanitizeMeta(in.GlobalsFileName))
		if in.GlobalsSHA256 != "" {
			noteLines.WriteString(" (sha256: ")
			noteLines.WriteString(sanitizeMeta(in.GlobalsSHA256))
			noteLines.WriteString(")")
		}
		noteLines.WriteString("\n")
	}
	profile := "generic"
	if in.Platform == platformpkg.Supabase {
		profile = "supabase"
	}
	restoreJobs := in.RestoreJobs
	if restoreJobs < 1 || restoreJobs > 8 {
		restoreJobs = 1
	}
	toolsList := "age pg_restore psql"
	decryptBlock := customDecryptBlock
	formatFlag := ""
	if in.ArchiveFormat == "directory_tar" {
		toolsList = "age pg_restore psql tar"
		decryptBlock = directoryTarDecryptBlock
		formatFlag = "--format=directory "
	}
	encHeader, versionCheck := encryptionFor(in.Recipient)
	versionCheck += pgToolChecksFor(in)
	return fmt.Sprintf(restoreScriptTemplate,
		sanitizeMeta(in.BackupUUID),
		sanitizeMeta(in.KeyID),
		sanitizeMeta(in.SHA256),
		sanitizeMeta(in.ArtifactFileName),
		noteLines.String(),
		tablesCheckFor(expectedTables),
		profile,
		encHeader,
		versionCheck,
		targetCompatChecksFor(in),
		strconv.Itoa(restoreJobs),
		toolsList,
		globalsApplyBlockFor(in),
		decryptBlock,
		formatFlag,
		pgclient.ExcludedInternalSchemasSQL)
}

const customDecryptBlock = `age --decrypt -i "$AGE_IDENTITY_FILE" -o "$DUMP_FILE" "$ENCRYPTED_FILE"
[ -s "$DUMP_FILE" ] || { echo "ERROR: decryption produced an empty file." >&2; exit 1; }`

const directoryTarDecryptBlock = `TAR_FILE="$WORK_DIR/archive.tar"
DUMP_FILE="$WORK_DIR/dumpdir"
age --decrypt -i "$AGE_IDENTITY_FILE" -o "$TAR_FILE" "$ENCRYPTED_FILE"
[ -s "$TAR_FILE" ] || { echo "ERROR: decryption produced an empty archive." >&2; exit 1; }
check_fd_entry() {
  E="$1"
  case "$E" in
    ""|"."|".."|*/*|*"\\"*) return 1 ;;
    toc.dat|blobs.toc) return 0 ;;
    blobs_*.toc)
      N="${E#blobs_}"
      N="${N%.toc}"
      case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    blob_*.dat.gz)  N="${E#blob_}"; N="${N%.dat.gz}";  case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    blob_*.dat.lz4) N="${E#blob_}"; N="${N%.dat.lz4}"; case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    blob_*.dat.zst) N="${E#blob_}"; N="${N%.dat.zst}"; case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    blob_*.dat)     N="${E#blob_}"; N="${N%.dat}";     case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    *.dat.gz)       N="${E%.dat.gz}";  case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    *.dat.lz4)      N="${E%.dat.lz4}"; case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    *.dat.zst)      N="${E%.dat.zst}"; case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    *.dat)          N="${E%.dat}";     case "$N" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac ;;
    *) return 1 ;;
  esac
}
TAR_VERBOSE="$WORK_DIR/tar.verbose"
tar -tvf "$TAR_FILE" > "$TAR_VERBOSE" || { echo "ERROR: could not inspect decrypted directory tar." >&2; exit 1; }
while IFS= read -r VLINE || [ -n "$VLINE" ]; do
  case "$VLINE" in
    -*) : ;;
    *) echo "ERROR: directory archive contains non-regular tar entry: $VLINE" >&2; exit 1 ;;
  esac
done < "$TAR_VERBOSE"
TAR_LIST="$WORK_DIR/tar.list"
tar -tf "$TAR_FILE" > "$TAR_LIST" || { echo "ERROR: could not list decrypted directory tar." >&2; exit 1; }
while IFS= read -r TAR_ENTRY || [ -n "$TAR_ENTRY" ]; do
  if ! check_fd_entry "$TAR_ENTRY"; then
    echo "ERROR: directory archive entry '$TAR_ENTRY' rejected by pg_dump -Fd allowlist." >&2
    exit 1
  fi
done < "$TAR_LIST"
mkdir -m 700 "$DUMP_FILE"
tar -xf "$TAR_FILE" -C "$DUMP_FILE" || { echo "ERROR: could not extract decrypted directory archive." >&2; exit 1; }
rm -f "$TAR_FILE"
[ -s "$DUMP_FILE/toc.dat" ] || { echo "ERROR: extracted directory archive is missing toc.dat." >&2; exit 1; }`

func globalsApplyBlockFor(in KitInput) string {
	wantSHA := ""
	if in.GlobalsSHA256 != "" {
		wantSHA = sanitizeMeta(in.GlobalsSHA256)
	}
	srcHost := sanitizeMeta(in.SourceHost)
	pwNote := "no role password hashes (exported with --no-role-passwords)"
	if in.GlobalsIncludesPasswords {
		pwNote = "INCLUDES ROLE PASSWORD HASHES (exported by superuser)"
	}
	shaCheck := ""
	if wantSHA != "" {
		shaCheck = `
  G_HASH=$(calc_sha256 "$GLOBALS_FILE") || { echo "ERROR: no sha256 tool available." >&2; exit 3; }
  if [ "$G_HASH" != "` + wantSHA + `" ]; then
    echo "ERROR: globals SHA-256 mismatch (want ` + wantSHA + `, got $G_HASH)." >&2
    exit 1
  fi`
	}
	return `
if [ "${SUPACOVE_APPLY_GLOBALS:-0}" = "1" ]; then
  if [ -z "$GLOBALS_FILE" ] || [ ! -f "$GLOBALS_FILE" ]; then
    echo "ERROR: SUPACOVE_APPLY_GLOBALS=1 requires a readable globals file as the 3rd argument." >&2
    exit 2
  fi` + shaCheck + `
  command -v awk >/dev/null 2>&1 || { echo "ERROR: SUPACOVE_APPLY_GLOBALS=1 requires awk in PATH." >&2; exit 3; }
  echo "Applying cluster globals from source ` + srcHost + ` (` + pwNote + `)..."
  EXISTING_ROLES=$(psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT count(*) FROM pg_roles WHERE left(rolname, 3) <> 'pg_' AND rolname NOT IN ('postgres', current_user)") || {
    echo "ERROR: could not inspect existing roles on target cluster." >&2
    exit 1
  }
  case "$EXISTING_ROLES" in
    ''|*[!0-9]*) echo "ERROR: non-numeric role count from target cluster." >&2; exit 1 ;;
  esac
  if [ "$EXISTING_ROLES" != "0" ] && [ "${SUPACOVE_GLOBALS_FORCE:-0}" != "1" ]; then
    echo "ERROR: target cluster already has $EXISTING_ROLES non-system role(s)." >&2
    echo "Refusing to apply globals over an existing cluster; set SUPACOVE_GLOBALS_FORCE=1 to proceed." >&2
    exit 1
  fi
  PROTECTED_ROLES_FILE="$WORK_DIR/protected.roles"
  EXISTING_ROLES_FILE="$WORK_DIR/existing.roles"
  psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT DISTINCT replace(replace(quote_ident(rolname), E'\\\\', E'\\\\\\\\'), E'\n', E'\\\\n') FROM pg_roles WHERE oid = 10 OR rolname IN ('postgres', current_user)" > "$PROTECTED_ROLES_FILE" || {
    echo "ERROR: could not inspect protected admin roles on target cluster." >&2
    exit 1
  }
  : > "$EXISTING_ROLES_FILE"
  if [ "${SUPACOVE_GLOBALS_FORCE:-0}" = "1" ]; then
    psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -At -c "SELECT DISTINCT replace(replace(quote_ident(rolname), E'\\\\', E'\\\\\\\\'), E'\n', E'\\\\n') FROM pg_roles WHERE left(rolname, 3) <> 'pg_'" > "$EXISTING_ROLES_FILE" || {
      echo "ERROR: could not list existing roles on target cluster." >&2
      exit 1
    }
  fi
  GLOBALS_RAW="$WORK_DIR/globals.raw.sql"
  GLOBALS_SQL="$WORK_DIR/globals.sql"
  GLOBALS_AWK="$WORK_DIR/filter_globals.awk"
  age --decrypt -i "$AGE_IDENTITY_FILE" -o "$GLOBALS_RAW" "$GLOBALS_FILE"
  [ -s "$GLOBALS_RAW" ] || { echo "ERROR: decrypted globals SQL is empty." >&2; exit 1; }
  cat > "$GLOBALS_AWK" <<'SUPACOVE_GLOBALS_AWK_EOF'
function esc_ident(s,   r) {
  r = s
  gsub(/\\/, "\\\\", r)
  gsub(/\n/, "\\n", r)
  return r
}
function next_sql_token(src, pos,   n, c, c2, start, out, depth) {
  n = length(src)
  while (pos <= n) {
    c = substr(src, pos, 1)
    if (c ~ /[ \t\r\n]/) { pos++; continue }
    if (c == "-" && substr(src, pos, 2) == "--") {
      pos += 2
      while (pos <= n && substr(src, pos, 1) != "\n") pos++
      continue
    }
    if (c == "/" && substr(src, pos, 2) == "/*") {
      depth = 1; pos += 2
      while (pos <= n && depth > 0) {
        c2 = substr(src, pos, 2)
        if (c2 == "/*") { depth++; pos += 2 }
        else if (c2 == "*/") { depth--; pos += 2 }
        else { pos++ }
      }
      continue
    }
    break
  }
  if (pos > n) { tok_val = ""; tok_end = pos; return 0 }
  c = substr(src, pos, 1)
  if (c == "\"") {
    out = "\""; pos++
    while (pos <= n) {
      c = substr(src, pos, 1)
      out = out c; pos++
      if (c == "\"") {
        if (pos <= n && substr(src, pos, 1) == "\"") { out = out "\""; pos++ }
        else break
      }
    }
    tok_val = out; tok_end = pos; return 1
  }
  if (c == "'") {
    out = "'"; pos++
    while (pos <= n) {
      c = substr(src, pos, 1)
      out = out c; pos++
      if (c == "'") {
        if (pos <= n && substr(src, pos, 1) == "'") { out = out "'"; pos++ }
        else break
      }
    }
    tok_val = out; tok_end = pos; return 1
  }
  if (c == ";") { tok_val = ";"; tok_end = pos + 1; return 1 }
  start = pos
  while (pos <= n) {
    c = substr(src, pos, 1)
    if (c ~ /[ \t\r\n;"']/ || (c == "-" && substr(src, pos, 2) == "--") || (c == "/" && substr(src, pos, 2) == "/*")) break
    pos++
  }
  tok_val = substr(src, start, pos - start); tok_end = pos; return 1
}
function should_skip_stmt(stmt,   pos, nt, t, u1, u2, u3, u4, i, role_key) {
  pos = 1; nt = 0
  while (nt < 12 && next_sql_token(stmt, pos)) {
    nt++; t[nt] = tok_val; pos = tok_end
  }
  if (nt == 0) return 0
  u1 = toupper(t[1]); u2 = (nt >= 2 ? toupper(t[2]) : ""); u3 = (nt >= 3 ? toupper(t[3]) : ""); u4 = (nt >= 4 ? toupper(t[4]) : "")
  if (apply_ts != "1") {
    if ((u1 == "CREATE" || u1 == "ALTER" || u1 == "DROP") && u2 == "TABLESPACE") return 1
    if (u1 == "COMMENT" && u2 == "ON" && u3 == "TABLESPACE") return 1
    if (u1 == "SECURITY" && u2 == "LABEL") {
      for (i = 3; i < nt; i++) {
        if (toupper(t[i]) == "ON" && toupper(t[i+1]) == "TABLESPACE") return 1
      }
    }
    if (u1 == "GRANT" || u1 == "REVOKE") {
      for (i = 2; i < nt; i++) {
        if (toupper(t[i]) == "ON" && toupper(t[i+1]) == "TABLESPACE") return 1
      }
    }
  }
  if (u1 == "CREATE" && u2 == "ROLE" && nt >= 3) {
    role_key = esc_ident(t[3])
    if (role_key in prot) { skipped_prot = 1; return 1 }
    if (role_key in exist) return 1
  }
  if (u1 == "ALTER" && u2 == "ROLE" && nt >= 4 && u4 == "WITH") {
    role_key = esc_ident(t[3])
    if (role_key in prot) { skipped_prot = 1; return 1 }
  }
  return 0
}
BEGIN {
  while ((getline line < prot_file) > 0) { if (line != "") prot[line] = 1 }
  close(prot_file)
  while ((getline line < exist_file) > 0) { if (line != "") exist[line] = 1 }
  close(exist_file)
  in_sq = 0; in_dq = 0; blk = 0; buf = ""; skipped_prot = 0
}
{
  if (!in_sq && !in_dq && blk == 0 && buf == "") {
    if ($0 ~ /^[ \t]*$/ || $0 ~ /^[ \t]*--/ || $0 ~ /^\\/) {
      print $0
      next
    }
  }
  line = $0 "\n"
  n = length(line); i = 1
  while (i <= n) {
    c = substr(line, i, 1)
    c2 = substr(line, i, 2)
    if (in_sq) {
      buf = buf c; i++
      if (c == "'") {
        if (i <= n && substr(line, i, 1) == "'") { buf = buf "'"; i++ }
        else in_sq = 0
      }
    } else if (in_dq) {
      buf = buf c; i++
      if (c == "\"") {
        if (i <= n && substr(line, i, 1) == "\"") { buf = buf "\""; i++ }
        else in_dq = 0
      }
    } else if (blk > 0) {
      if (c2 == "/*") { blk++; buf = buf c2; i += 2 }
      else if (c2 == "*/") { blk--; buf = buf c2; i += 2 }
      else { buf = buf c; i++ }
    } else {
      if (c2 == "--") {
        buf = buf substr(line, i)
        i = n + 1
      } else if (c2 == "/*") {
        blk = 1; buf = buf c2; i += 2
      } else if (c == "'") {
        in_sq = 1; buf = buf c; i++
      } else if (c == "\"") {
        in_dq = 1; buf = buf c; i++
      } else if (c == ";") {
        buf = buf ";"
        if (substr(line, i + 1, 1) == "\n") { buf = buf "\n"; i += 2 }
        else i++
        if (!should_skip_stmt(buf)) printf "%s", buf
        buf = ""
      } else {
        buf = buf c; i++
      }
    }
  }
}
END {
  if (buf != "" && !should_skip_stmt(buf)) printf "%s", buf
  if (skipped_prot) print "Note: skipped CREATE/ALTER ROLE WITH for target bootstrap/current admin role(s) to preserve active restore credentials." > "/dev/stderr"
}
SUPACOVE_GLOBALS_AWK_EOF
  awk -v prot_file="$PROTECTED_ROLES_FILE" -v exist_file="$EXISTING_ROLES_FILE" -v apply_ts="${SUPACOVE_APPLY_TABLESPACES:-0}" -f "$GLOBALS_AWK" "$GLOBALS_RAW" > "$GLOBALS_SQL" || {
    echo "ERROR: failed filtering companion globals SQL." >&2
    exit 1
  }
  psql --dbname="$TARGET_URL" -X -v ON_ERROR_STOP=1 -f "$GLOBALS_SQL" || {
    echo "ERROR: failed applying companion globals SQL to target cluster." >&2
    exit 1
  }
  rm -f "$GLOBALS_RAW" "$GLOBALS_SQL" "$GLOBALS_AWK" "$PROTECTED_ROLES_FILE" "$EXISTING_ROLES_FILE"
fi`
}

// GenerateRecoveryGuide returns platform-specific recovery guidance text.
func GenerateRecoveryGuide(p platformpkg.Platform) string {
	notes := platformpkg.RecoveryNotes(p)
	return strings.Join(notes, "\n")
}
