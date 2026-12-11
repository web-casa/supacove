package recovery

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	platformpkg "github.com/web-casa/supacove/backend/internal/platform"
)

func TestRestoreScriptPG19Gates(t *testing.T) {
	in := KitInput{
		BackupUUID:                "job-42",
		Platform:                  platformpkg.Generic,
		ArtifactFileName:          "backup-job42.dump.age",
		SHA256:                    "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		KeyID:                     "abc123",
		MinRestoreMajor:           19,
		MinTargetMajor:            18,
		Compression:               "zstd:level=3,long",
		StandardConformingStrings: "off",
		ClientMajor:               17,
	}
	script := GenerateRestoreScriptWithTables(in, 3)

	// 1) Must be valid POSIX sh syntax.
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "restore.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("sh -n failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(script, "# Minimum pg_restore major: 19") {
		t.Fatalf("script missing MinRestoreMajor header comment")
	}
	if !strings.Contains(script, "# Minimum target PostgreSQL major: 18") {
		t.Fatalf("script missing MinTargetMajor header comment")
	}
	if !strings.Contains(script, "# Archive compression: zstd:level=3,long") {
		t.Fatalf("script missing Compression header comment")
	}
	if !strings.Contains(script, `pg_restore --list "$DUMP_FILE" >/dev/null`) {
		t.Fatalf("generic restore branch missing pg_restore --list pre-check")
	}

	// 2) Mock pg_restore 17 -> must exit 3 before touching DB.
	mockBin := t.TempDir()
	writeMock := func(name, body string) {
		if err := os.WriteFile(filepath.Join(mockBin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeMock("age", "#!/bin/sh\nexit 0\n")
	writeMock("psql", "#!/bin/sh\necho 0\nexit 0\n")
	writeMock("pg_restore", "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'pg_restore (PostgreSQL) 17.4'; exit 0; fi\nexit 0\n")

	encFile := filepath.Join(dir, "backup-job42.dump.age")
	if err := os.WriteFile(encFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", scriptPath, "postgresql://u@127.0.0.1/db", encFile)
	cmd.Env = []string{
		"PATH=" + mockBin + ":/usr/bin:/bin",
		"AGE_IDENTITY_FILE=/tmp/id.txt",
		"TMPDIR=" + dir,
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected exit 3 for pg_restore 17, got success:\n%s", string(out))
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("exit code = %v, want 3; out:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "requires pg_restore >= 19") {
		t.Fatalf("unexpected error output:\n%s", string(out))
	}

	// 3) Mock pg_restore 19 + target PG 190000 with scs=off & ClientMajor=17 -> must exit 3.
	writeMock("pg_restore", "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'pg_restore (PostgreSQL) 19.0'; exit 0; fi\nexit 0\n")
	writeMock("psql", `#!/bin/sh
SQL=""
for a in "$@"; do SQL="$a"; done
case "$SQL" in
  *"server_version_num"*) echo "190000" ;;
  *) echo "0" ;;
esac
exit 0
`)
	cmd2 := exec.Command("sh", scriptPath, "postgresql://u@127.0.0.1/db", encFile)
	cmd2.Env = []string{
		"PATH=" + mockBin + ":/usr/bin:/bin",
		"AGE_IDENTITY_FILE=/tmp/id.txt",
		"TMPDIR=" + dir,
	}
	out2, err2 := cmd2.CombinedOutput()
	if err2 == nil {
		t.Fatalf("expected exit 3 for PG 19 target with scs=off pre-19 dump, got success:\n%s", string(out2))
	}
	var ee2 *exec.ExitError
	if !errors.As(err2, &ee2) || ee2.ExitCode() != 3 {
		t.Fatalf("exit code = %v, want 3; out:\n%s", err2, string(out2))
	}
	if !strings.Contains(string(out2), "standard_conforming_strings=on") {
		t.Fatalf("unexpected error output:\n%s", string(out2))
	}

	// 4) Target PG 17 (170004) with MinTargetMajor=18 -> must exit 3 before touching DB.
	writeMock("psql", `#!/bin/sh
SQL=""
for a in "$@"; do SQL="$a"; done
case "$SQL" in
  *"server_version_num"*) echo "170004" ;;
  *) echo "0" ;;
esac
exit 0
`)
	cmd3 := exec.Command("sh", scriptPath, "postgresql://u@127.0.0.1/db", encFile)
	cmd3.Env = []string{
		"PATH=" + mockBin + ":/usr/bin:/bin",
		"AGE_IDENTITY_FILE=/tmp/id.txt",
		"TMPDIR=" + dir,
	}
	out3, err3 := cmd3.CombinedOutput()
	if err3 == nil {
		t.Fatalf("expected exit 3 for target PG 17 with MinTargetMajor=18, got success:\n%s", string(out3))
	}
	var ee3 *exec.ExitError
	if !errors.As(err3, &ee3) || ee3.ExitCode() != 3 {
		t.Fatalf("exit code = %v, want 3; out:\n%s", err3, string(out3))
	}
	if !strings.Contains(string(out3), "requires target PostgreSQL >= 18") {
		t.Fatalf("unexpected error output:\n%s", string(out3))
	}
}
