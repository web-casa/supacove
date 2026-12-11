package dumper

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDumperSubprocessEnvIsolatesHomeForRequire(t *testing.T) {
	t.Setenv("HOME", "/tmp/ambient-home-with-root-crt")
	t.Setenv("PGSSLROOTCERT", "/tmp/inherited-ca.pem")
	t.Setenv("PGPASSWORD", "leaked")

	passDir := t.TempDir()
	passFile := filepath.Join(passDir, "pgpass")

	env := dumperSubprocessEnv(passFile, "require")
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}

	if envMap["HOME"] != passDir {
		t.Fatalf("HOME = %q, want isolated passDir %q for sslmode=require", envMap["HOME"], passDir)
	}
	if _, has := envMap["PGSSLROOTCERT"]; has {
		t.Fatalf("PGSSLROOTCERT must not be set for sslmode=require, got %q", envMap["PGSSLROOTCERT"])
	}
	if _, has := envMap["PGPASSWORD"]; has {
		t.Fatal("inherited PGPASSWORD must be stripped")
	}
	if envMap["PGPASSFILE"] != passFile {
		t.Fatalf("PGPASSFILE = %q, want %q", envMap["PGPASSFILE"], passFile)
	}
}
