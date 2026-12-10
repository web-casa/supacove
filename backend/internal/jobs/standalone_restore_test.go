package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/dumper"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	"github.com/web-casa/supacove/backend/internal/platform"
	"github.com/web-casa/supacove/backend/internal/recovery"
)

// Standalone recovery (quality plan: "restore must work from the final
// storage object with the independently stored key and the documentation
// alone"): NO application instance, NO metadata database, NO session — the
// inputs are exactly three: the committed ciphertext, an age identity file
// written outside the app, and the generated recovery script. The restore
// must reproduce the source rows in an isolated PostgreSQL.
func TestStandaloneRestoreWithoutApplicationState(t *testing.T) {
	requireDocker(t)
	for _, tool := range []string{"age", "sha256sum", "psql", "pg_restore"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("host tool %s unavailable", tool)
		}
	}
	uri := startTestPostgres(t)
	const rows = 120
	seedTestTable(t, uri, rows)
	ci, err := pgclient.ParseURI(uri)
	if err != nil {
		t.Fatal(err)
	}

	ci0, perr := pgclient.ParseURI(uri)
	if perr != nil {
		t.Fatal(perr)
	}
	tr, terr := pgclient.Test(context.Background(), ci0)
	if terr != nil {
		t.Fatalf("probe server: %v", terr)
	}
	// Skip when the host cannot supply a pg_dump as new as the server —
	// otherwise "environment gap" would surface as a code failure
	// (fresh-review P2-1).
	staging := t.TempDir()
	cfg := dumper.Config{StagingDir: staging}
	if _, _, _, cerr := cfg.FindClient(tr.ServerMajor); cerr != nil {
		t.Skipf("no host pg_dump for server major %d: %v", tr.ServerMajor, cerr)
	}

	// --- the ONLY key material: classic X25519 works on any host age >= 1.0 ---
	identity, recipient, err := agekey.GenerateClassic()
	if err != nil {
		t.Fatal(err)
	}

	// --- produce the artifact with the real dump kernel, no Runner/Store ---
	res, rerr := cfg.Run(context.Background(), 9001, dumper.Target{
		Conn:        ci,
		Recipient:   recipient,
		ServerMajor: tr.ServerMajor, // probed, exactly like the production path
	})
	if rerr != nil {
		t.Fatalf("standalone dump: %v", rerr)
	}
	if res.ArtifactPath == "" || res.SHA256 == "" {
		t.Fatal("committed artifact must carry path and sha256")
	}

	// --- simulate the disaster: only the object + the offline key survive ---
	vault := t.TempDir()
	artifactName := "backup-standalone.dump.age"
	cipher, err := os.ReadFile(res.ArtifactPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, artifactName), cipher, 0o600); err != nil {
		t.Fatal(err)
	}
	identityFile := filepath.Join(vault, "identity.txt")
	if err := os.WriteFile(identityFile, []byte(identity+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kit := recovery.GenerateRestoreScriptWithTables(recovery.KitInput{
		BackupUUID:       "standalone-restore",
		Platform:         platform.Generic,
		ArtifactFileName: artifactName,
		SHA256:           res.SHA256,
		KeyID:            agekey.Fingerprint(recipient),
		Recipient:        recipient,
	}, 1)
	scriptPath := filepath.Join(vault, "restore.sh")
	if err := os.WriteFile(scriptPath, []byte(kit), 0o700); err != nil {
		t.Fatal(err)
	}

	targetDB := fmt.Sprintf("standalone_%d", time.Now().UnixNano()%1e6)
	if out, err := exec.Command("docker", "exec", pgContainer, "psql", "-U", "postgres",
		"-c", "CREATE DATABASE "+targetDB).CombinedOutput(); err != nil {
		t.Fatalf("create target db: %v: %s", err, out)
	}
	uriTail := uri[strings.LastIndex(uri, "@")+1:]
	hostPort := uriTail[:strings.Index(uriTail, "/")]
	target := fmt.Sprintf("postgresql://postgres@%s/%s?sslmode=disable", hostPort, targetDB)

	cmd := exec.Command("sh", scriptPath, target, filepath.Join(vault, artifactName))
	cmd.Dir = vault
	cmd.Env = append(os.Environ(),
		"AGE_IDENTITY_FILE="+identityFile,
		"PGPASSWORD="+ci.Password,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("standalone restore failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "Restored 1 user tables.") {
		t.Fatalf("restore output missing table-count gate:\n%s", out)
	}

	// Data proof from the isolated target — the app never participated.
	got, err := exec.Command("docker", "exec", pgContainer, "psql", "-U", "postgres",
		"-d", targetDB, "-At", "-c", "SELECT count(*), max(id) FROM m1test").CombinedOutput()
	if err != nil {
		t.Fatalf("verify restored data: %v: %s", err, got)
	}
	want := fmt.Sprintf("%d|%d", rows, rows)
	if strings.TrimSpace(string(got)) != want {
		t.Fatalf("restored data = %q, want %q", strings.TrimSpace(string(got)), want)
	}

	// Corruption gate: a single flipped byte must stop the restore BEFORE
	// any decrypt/restore work (hash gate), still without app state.
	tampered := filepath.Join(vault, "tampered.dump.age")
	bad := make([]byte, len(cipher))
	copy(bad, cipher)
	bad[len(bad)/2] ^= 0xFF
	if err := os.WriteFile(tampered, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	script2 := strings.ReplaceAll(kit, artifactName, "tampered.dump.age")
	script2Path := filepath.Join(vault, "restore-tampered.sh")
	if err := os.WriteFile(script2Path, []byte(script2), 0o700); err != nil {
		t.Fatal(err)
	}
	// A FRESH empty database: any table appearing in it proves the tamper
	// gate failed to stop before pg_restore.
	tamperDB := fmt.Sprintf("tamper_%d", time.Now().UnixNano()%1e6)
	if out2, cerr := exec.Command("docker", "exec", pgContainer, "psql", "-U", "postgres",
		"-c", "CREATE DATABASE "+tamperDB).CombinedOutput(); cerr != nil {
		t.Fatalf("create tamper db: %v: %s", cerr, out2)
	}
	tamperTarget := fmt.Sprintf("postgresql://postgres@%s/%s?sslmode=disable", hostPort, tamperDB)
	cmd = exec.Command("sh", script2Path, tamperTarget, tampered)
	cmd.Dir = vault
	cmd.Env = append(os.Environ(), "AGE_IDENTITY_FILE="+identityFile, "PGPASSWORD="+ci.Password)
	out, err = cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("tampered ciphertext restored successfully:\n%s", out)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("tampered restore failed unexpectedly: %v\n%s", err, out)
	}
	// The hash gate exits before ANY decryption or restore work: the kit's
	// documented mismatch exit code is 1 and the message names the SHA-256
	// comparison. A failure from age/pg_restore would mean the gate is gone.
	if ee.ExitCode() != 1 || !strings.Contains(strings.ToUpper(string(out)), "SHA-256") {
		t.Fatalf("expected the SHA-256 gate (exit 1), got exit %d:\n%s", ee.ExitCode(), out)
	}
	// No decrypt/restore may have run: the target database stays empty.
	got, gerr := exec.Command("docker", "exec", pgContainer, "psql", "-U", "postgres",
		"-d", tamperDB, "-At", "-c", "SELECT count(*) FROM information_schema.tables WHERE table_schema='public'").CombinedOutput()
	if gerr != nil {
		t.Fatalf("count target tables: %v", gerr)
	}
	if strings.TrimSpace(string(got)) != "0" {
		t.Errorf("tampered restore must stop before pg_restore; target has %s tables", strings.TrimSpace(string(got)))
	}

	// Post-quantum hybrid branch (ML-KEM-768 + X25519): always verify Go
	// DecryptStream roundtrip and either full restore.sh execution (when host
	// age >= 1.3.0) or explicit exit-3 version refusal (when host age < 1.3.0).
	pqID, pqRcp, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pqRes, pqErr := cfg.Run(context.Background(), 9002, dumper.Target{
		Conn:        ci,
		Recipient:   pqRcp,
		ServerMajor: tr.ServerMajor,
	})
	if pqErr != nil {
		t.Fatalf("PQ standalone dump: %v", pqErr)
	}
	pqCipher, err := os.ReadFile(pqRes.ArtifactPath)
	if err != nil {
		t.Fatal(err)
	}
	var plainCheck strings.Builder
	if err := agekey.DecryptStream(pqID, strings.NewReader(string(pqCipher)), &plainCheck); err != nil || plainCheck.Len() == 0 {
		t.Fatalf("Go PQ DecryptStream failed: err=%v len=%d", err, plainCheck.Len())
	}
	pqVault := t.TempDir()
	pqName := "backup-pq.dump.age"
	if err := os.WriteFile(filepath.Join(pqVault, pqName), pqCipher, 0o600); err != nil {
		t.Fatal(err)
	}
	pqIDFile := filepath.Join(pqVault, "pq-identity.txt")
	if err := os.WriteFile(pqIDFile, []byte(pqID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pqKit := recovery.GenerateRestoreScriptWithTables(recovery.KitInput{
		BackupUUID:       "standalone-pq",
		Platform:         platform.Generic,
		ArtifactFileName: pqName,
		SHA256:           pqRes.SHA256,
		KeyID:            agekey.Fingerprint(pqRcp),
		Recipient:        pqRcp,
	}, 1)
	pqScript := filepath.Join(pqVault, "restore.sh")
	if err := os.WriteFile(pqScript, []byte(pqKit), 0o700); err != nil {
		t.Fatal(err)
	}
	pqDB := fmt.Sprintf("standalone_pq_%d", time.Now().UnixNano()%1e6)
	if out3, cerr := exec.Command("docker", "exec", pgContainer, "psql", "-U", "postgres",
		"-c", "CREATE DATABASE "+pqDB).CombinedOutput(); cerr != nil {
		t.Fatalf("create pq target db: %v: %s", cerr, out3)
	}
	pqTarget := fmt.Sprintf("postgresql://postgres@%s/%s?sslmode=disable", hostPort, pqDB)
	pqCmd := exec.Command("sh", pqScript, pqTarget, filepath.Join(pqVault, pqName))
	pqCmd.Dir = pqVault
	pqCmd.Env = append(os.Environ(), "AGE_IDENTITY_FILE="+pqIDFile, "PGPASSWORD="+ci.Password)
	pqOut, pqRunErr := pqCmd.CombinedOutput()
	if hostAgeSupportsPQ() {
		if pqRunErr != nil {
			t.Fatalf("PQ standalone restore failed on age >= 1.3.0: %v\n%s", pqRunErr, pqOut)
		}
		if !strings.Contains(string(pqOut), "Restored 1 user tables.") {
			t.Fatalf("PQ restore output missing table-count gate:\n%s", pqOut)
		}
	} else {
		var pqEE *exec.ExitError
		if !errors.As(pqRunErr, &pqEE) || pqEE.ExitCode() != 3 || !strings.Contains(string(pqOut), "1.3.0") {
			t.Fatalf("expected exit 3 version refusal on host age < 1.3.0, got err=%v\n%s", pqRunErr, pqOut)
		}
	}
}

func hostAgeSupportsPQ() bool {
	out, err := exec.Command("age", "--version").CombinedOutput()
	if err != nil {
		return false
	}
	for _, tok := range strings.Fields(string(out)) {
		v := strings.TrimPrefix(tok, "v")
		base, pre, _ := strings.Cut(strings.Split(v, "+")[0], "-")
		parts := strings.Split(base, ".")
		if len(parts) < 2 {
			continue
		}
		var maj, min, patch int
		if _, err := fmt.Sscanf(parts[0], "%d", &maj); err != nil {
			continue
		}
		if _, err := fmt.Sscanf(parts[1], "%d", &min); err != nil {
			continue
		}
		if len(parts) >= 3 {
			_, _ = fmt.Sscanf(parts[2], "%d", &patch)
		}
		if maj > 1 || (maj == 1 && min > 3) || (maj == 1 && min == 3 && (patch > 0 || pre == "")) {
			return true
		}
		return false
	}
	return false
}
