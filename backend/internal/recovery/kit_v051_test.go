package recovery

import (
	"os/exec"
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
		"PROTECTED_ROLES=",
		"WHERE oid = 10 OR rolname IN ('postgres', current_user)",
		"EXISTING_ROLE_IDENTS=",
		"skipped CREATE/ALTER ROLE WITH for target bootstrap/current admin role(s)",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("expected globals filter to contain %q", want)
		}
	}
}
