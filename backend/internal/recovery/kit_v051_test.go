package recovery

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	platformpkg "github.com/web-casa/supacove/backend/internal/platform"
)

func TestRestoreScriptV051DirectoryTarAndGlobalsSyntax(t *testing.T) {
	script := GenerateRestoreScriptWithTables(KitInput{
		BackupUUID:               "job-99",
		Platform:                 platformpkg.Generic,
		ArtifactFileName:         "backup-job99.dir.tar.age",
		ArchiveFormat:            "directory_tar",
		RestoreJobs:              4,
		SelectionRule:            "included schemas: public; table data excluded: public.audit_logs\n$(evil)",
		GlobalsFileName:          "backup-job99.globals.sql.age",
		GlobalsSHA256:            strings.Repeat("b", 64),
		GlobalsIncludesPasswords: true,
		SourceHost:               "pg1.internal.local",
		SHA256:                   strings.Repeat("a", 64),
		KeyID:                    "abcdef0123456789",
		MinRestoreMajor:          18,
		MinTargetMajor:           18,
		Compression:              "zstd:3",
	}, 5)

	// Verify strict POSIX sh syntax.
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -n failed: %v\n%s", err, string(out))
	}

	// Verify key security invariants and features.
	for _, want := range []string{
		"for tool in age pg_restore psql tar;",
		"check_fd_entry()",
		"--format=directory",
		`RESTORE_JOBS="${SUPACOVE_RESTORE_JOBS:-4}"`,
		"SUPACOVE_WORKDIR",
		"SUPACOVE_APPLY_GLOBALS",
		"SUPACOVE_GLOBALS_FORCE",
		"SUPACOVE_APPLY_TABLESPACES",
		"channel_binding|target_session_attrs",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("expected script to contain %q", want)
		}
	}

	// Ensure SelectionRule injection was neutralized and cannot break comment line.
	if strings.Contains(script, "$(evil)") {
		t.Fatal("unsanitized SelectionRule leaked into script")
	}

	// Verify protected bootstrap/current admin role filter & force idempotency hooks exist.
	for _, want := range []string{
		"PROTECTED_ROLES_FILE=",
		"WHERE oid = 10 OR rolname IN ('postgres', current_user)",
		"left(rolname, 3) <> 'pg_'",
		"EXISTING_ROLES_FILE=",
		"SUPACOVE_GLOBALS_AWK_EOF",
		"skipped CREATE/ALTER ROLE WITH for target bootstrap/current admin role(s)",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("expected globals filter to contain %q", want)
		}
	}
}

func TestRestoreScriptGlobalsFilterBehavior(t *testing.T) {
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("awk not installed")
	}
	script := GenerateRestoreScriptWithTables(KitInput{
		BackupUUID:               "job-101",
		Platform:                 platformpkg.Generic,
		ArtifactFileName:         "backup-job101.dir.tar.age",
		ArchiveFormat:            "directory_tar",
		RestoreJobs:              2,
		GlobalsFileName:          "backup-job101.globals.sql.age",
		GlobalsSHA256:            strings.Repeat("b", 64),
		GlobalsIncludesPasswords: true,
		SourceHost:               "pg1.internal.local",
		SHA256:                   strings.Repeat("a", 64),
		KeyID:                    "abcdef0123456789",
	}, 1)

	// Extract the exact awk program embedded in restore.sh so we test the real shipped filter.
	const startMarker = "<<'SUPACOVE_GLOBALS_AWK_EOF'\n"
	const endMarker = "\nSUPACOVE_GLOBALS_AWK_EOF"
	sIdx := strings.Index(script, startMarker)
	if sIdx < 0 {
		t.Fatal("could not locate SUPACOVE_GLOBALS_AWK_EOF start marker")
	}
	rest := script[sIdx+len(startMarker):]
	eIdx := strings.Index(rest, endMarker)
	if eIdx < 0 {
		t.Fatal("could not locate SUPACOVE_GLOBALS_AWK_EOF end marker")
	}
	awkProg := rest[:eIdx]

	dir := t.TempDir()
	awkPath := filepath.Join(dir, "filter.awk")
	protPath := filepath.Join(dir, "protected.roles")
	existPath := filepath.Join(dir, "existing.roles")
	rawPath := filepath.Join(dir, "globals.raw.sql")

	if err := os.WriteFile(awkPath, []byte(awkProg), 0o600); err != nil {
		t.Fatal(err)
	}
	// Protected roles include: postgres, a quoted role containing " WITH ", and a role with an embedded newline.
	if err := os.WriteFile(protPath, []byte("postgres\n\"a WITH b\"\n\"line1\\nline2\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Existing roles (for FORCE mode) include ordinary role "pgadmin" (must not be treated as pg_*).
	if err := os.WriteFile(existPath, []byte("pgadmin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rawSQL := `--
-- PostgreSQL database cluster dump
--

\restrict abc123TOKEN

SET default_transaction_read_only = off;

CREATE ROLE postgres;
ALTER ROLE postgres WITH SUPERUSER PASSWORD 'source_pw';
ALTER ROLE postgres SET search_path TO public;
CREATE ROLE "a WITH b";
ALTER ROLE "a WITH b" WITH SUPERUSER PASSWORD 'should_be_skipped';
CREATE ROLE "line1
line2";
ALTER ROLE "line1
line2" WITH SUPERUSER PASSWORD 'newline_pw';
CREATE ROLE pgadmin;
ALTER ROLE pgadmin WITH LOGIN PASSWORD 'pgadmin_pw';
CREATE ROLE app_writer;
ALTER ROLE app_writer WITH LOGIN PASSWORD 'writer_pw';
COMMENT ON ROLE app_writer IS 'first line
CREATE ROLE postgres;
ALTER ROLE "a WITH b" WITH SUPERUSER;
last line';
GRANT pg_read_all_data TO app_writer GRANTED BY postgres;
CREATE TABLESPACE ts_extra OWNER postgres LOCATION '/var/lib/postgresql/ts_extra';
GRANT ALL ON TABLESPACE ts_extra TO app_writer;
COMMENT ON TABLESPACE ts_extra IS 'extra ts';

\unrestrict abc123TOKEN
`
	if err := os.WriteFile(rawPath, []byte(rawSQL), 0o600); err != nil {
		t.Fatal(err)
	}

	outBytes, err := exec.Command("awk", "-v", "prot_file="+protPath, "-v", "exist_file="+existPath, "-v", "apply_ts=0", "-f", awkPath, rawPath).Output()
	if err != nil {
		t.Fatalf("awk filter failed: %v", err)
	}
	filtered := string(outBytes)

	// Must be skipped:
	for _, forbidden := range []string{
		"ALTER ROLE postgres WITH SUPERUSER",
		`CREATE ROLE "a WITH b";`,
		`ALTER ROLE "a WITH b" WITH SUPERUSER PASSWORD 'should_be_skipped'`,
		"CREATE ROLE \"line1\nline2\";",
		"ALTER ROLE \"line1\nline2\" WITH SUPERUSER",
		"CREATE ROLE pgadmin;",
		"CREATE TABLESPACE ts_extra",
		"GRANT ALL ON TABLESPACE ts_extra",
		"COMMENT ON TABLESPACE ts_extra",
	} {
		if strings.Contains(filtered, forbidden) {
			t.Errorf("filtered SQL should have skipped %q, got:\n%s", forbidden, filtered)
		}
	}

	// Must be preserved intact:
	for _, required := range []string{
		`\restrict abc123TOKEN`,
		`\unrestrict abc123TOKEN`,
		"ALTER ROLE postgres SET search_path TO public;",
		"ALTER ROLE pgadmin WITH LOGIN PASSWORD 'pgadmin_pw';",
		"CREATE ROLE app_writer;",
		"ALTER ROLE app_writer WITH LOGIN PASSWORD 'writer_pw';",
		"COMMENT ON ROLE app_writer IS 'first line\nCREATE ROLE postgres;\nALTER ROLE \"a WITH b\" WITH SUPERUSER;\nlast line';",
		"GRANT pg_read_all_data TO app_writer GRANTED BY postgres;",
	} {
		if !strings.Contains(filtered, required) {
			t.Errorf("filtered SQL lost required content %q, got:\n%s", required, filtered)
		}
	}

	// Verify apply_ts=1 preserves tablespace statements while still protecting admin roles.
	outTS, err := exec.Command("awk", "-v", "prot_file="+protPath, "-v", "exist_file="+existPath, "-v", "apply_ts=1", "-f", awkPath, rawPath).Output()
	if err != nil {
		t.Fatalf("awk filter (apply_ts=1) failed: %v", err)
	}
	if !strings.Contains(string(outTS), "CREATE TABLESPACE ts_extra") {
		t.Fatalf("apply_ts=1 must preserve CREATE TABLESPACE, got:\n%s", string(outTS))
	}
	if strings.Contains(string(outTS), `ALTER ROLE "a WITH b" WITH SUPERUSER PASSWORD 'should_be_skipped'`) {
		t.Fatalf("apply_ts=1 must still skip protected role ALTER ROLE WITH")
	}
}
