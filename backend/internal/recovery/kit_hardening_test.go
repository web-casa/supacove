package recovery

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	platformpkg "github.com/web-casa/supacove/backend/internal/platform"
)

func TestKitKeywordConninfoAllowlistAndNonEmptyDelta(t *testing.T) {
	work := t.TempDir()
	binDir := filepath.Join(work, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Stub age, pg_restore, psql (returns 3 pre-tables, then 5 post-tables = delta 2).
	stateFile := filepath.Join(work, "psql-count")
	writeExec := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\n"+content+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeExec("age", `out=""; while [ $# -gt 0 ]; do if [ "$1" = "-o" ]; then out="$2"; shift 2; else shift; fi; done; printf 'dummy' > "$out"`)
	writeExec("pg_restore", `exit 0`)
	writeExec("psql", `
if [ ! -f "`+stateFile+`" ]; then
  echo 1 > "`+stateFile+`"
  echo 3
else
  echo 5
fi`)

	cipherPath := filepath.Join(work, "backup.dump.age")
	payload := []byte("ciphertext-bytes")
	if err := os.WriteFile(cipherPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	script := GenerateRestoreScriptWithTables(KitInput{
		BackupUUID:       "job-99",
		Platform:         platformpkg.Generic,
		ArtifactFileName: "backup.dump.age",
		SHA256:           hex.EncodeToString(sum[:]),
		KeyID:            "age1test",
	}, 2)
	scriptPath := filepath.Join(work, "restore.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	runKit := func(target string, extraEnv ...string) (string, error) {
		cmd := exec.Command("sh", scriptPath, target, cipherPath)
		cmd.Env = append([]string{
			"PATH=" + binDir + ":/usr/bin:/bin",
			"AGE_IDENTITY_FILE=/tmp/id.txt",
			"PGPASSWORD=pw",
		}, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Legitimate hostname containing "password" must NOT be false-positived, and
	// SUPACOVE_ALLOW_NONEMPTY=1 with delta (5 - 3 == 2) must succeed.
	if out, err := runKit("host=my-password.internal dbname=app user=postgres sslmode=require", "SUPACOVE_ALLOW_NONEMPTY=1"); err != nil {
		t.Fatalf("legal keyword conninfo + allow_nonempty failed: %v\n%s", err, out)
	}

	// passfile and spaced password in keyword conninfo must be refused.
	for _, bad := range []string{
		"host=db dbname=app passfile=/etc/passwd",
		"host=db dbname=app password = secret",
		"host=db dbname=app PASSWORD=secret",
		"host='db' dbname=app",
	} {
		out, err := runKit(bad)
		if err == nil {
			t.Errorf("expected refusal for %q, but succeeded:\n%s", bad, out)
		}
		if !strings.Contains(out, "ERROR:") {
			t.Errorf("expected ERROR message for %q, got:\n%s", bad, out)
		}
	}
}
