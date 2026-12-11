package verifier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/web-casa/supacove/backend/internal/agekey"
)

func makePGStubBinDir(t *testing.T, pgMajor string, markerDir string) string {
	t.Helper()
	bin := t.TempDir()
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("postgres", "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"postgres (PostgreSQL) "+pgMajor+".0\"; exit 0; fi\nexit 0\n")
	stub("initdb", `#!/bin/sh
printf '%s\n' "$@" > "`+filepath.Join(markerDir, "initdb.args")+`"
while [ $# -gt 0 ]; do
  if [ "$1" = "-D" ]; then DATA="$2"; shift 2; continue; fi
  shift
done
mkdir -p "$DATA"
exit 0
`)
	stub("pg_ctl", `#!/bin/sh
exit 0
`)
	stub("pg_restore", `#!/bin/sh
if [ "$1" = "--list" ]; then
  echo "1; 1 1 TABLE public t postgres"
  exit 0
fi
exit 0
`)
	stub("psql", `#!/bin/sh
SQL=""
for a in "$@"; do SQL="$a"; done
case "$SQL" in
  *"sb_roles_"*)
    printf '%s\n' "$SQL" >> "`+filepath.Join(markerDir, "roles.sql")+`"
    exit 0 ;;
  *"pg_largeobject_metadata"*)
    printf 'REL\037r\037public\037t\037\nLO\037\037\0370\037\n'
    exit 0 ;;
  *"_sb_row_audit"*)
    printf 'public\037t\03742\037exact\n'
    exit 0 ;;
  *"pg_tables"*)
    echo "1"
    exit 0 ;;
  *"version()"*)
    echo "PostgreSQL `+pgMajor+`.0"
    exit 0 ;;
  *"server_version_num"*)
    echo "`+pgMajor+`"
    exit 0 ;;
esac
exit 0
`)
	return bin
}

func makeEncryptedDummyArtifact(t *testing.T) (identity, path, shaHex string) {
	t.Helper()
	id, rcp, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "art.dump.age")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := agekey.EncryptStream(rcp, strings.NewReader("PGDMP-FAKE"), f); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return id, p, hex.EncodeToString(sum[:])
}

func TestVerifierPreInitdbVersionAndPG19SCSGuards(t *testing.T) {
	id, artPath, shaHex := makeEncryptedDummyArtifact(t)

	// 1) Embedded PG 18 must fail fast BEFORE initdb when MinRestoreMajor=19.
	marker18 := t.TempDir()
	v18, err := New(Config{PGBin: makePGStubBinDir(t, "18", marker18), BaseDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res := v18.Verify(context.Background(), Input{
		CiphertextPath:  artPath,
		SHA256Hex:       shaHex,
		Identity:        id,
		ExpectedTables:  1,
		SourceMajor:     18,
		MinRestoreMajor: 19,
	})
	if res.Status != StatusUnsupported {
		t.Fatalf("PG18 verifying MinRestoreMajor=19: status=%q detail=%q, want unsupported", res.Status, res.Detail)
	}
	if _, err := os.Stat(filepath.Join(marker18, "initdb.args")); !os.IsNotExist(err) {
		t.Fatal("initdb was invoked despite pre-initdb major version rejection")
	}

	// 2) Embedded PG 19 must fail fast BEFORE initdb when scs=off and ClientMajor < 19.
	marker19 := t.TempDir()
	v19, err := New(Config{PGBin: makePGStubBinDir(t, "19", marker19), BaseDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	resSCS := v19.Verify(context.Background(), Input{
		CiphertextPath:            artPath,
		SHA256Hex:                 shaHex,
		Identity:                  id,
		ExpectedTables:            1,
		SourceMajor:               16,
		ClientMajor:               16,
		StandardConformingStrings: "off",
	})
	if resSCS.Status != StatusUnsupported || !strings.Contains(resSCS.Detail, "standard_conforming_strings") {
		t.Fatalf("PG19 scs=off guard: status=%q detail=%q, want unsupported mentioning standard_conforming_strings", resSCS.Status, resSCS.Detail)
	}
	if _, err := os.Stat(filepath.Join(marker19, "initdb.args")); !os.IsNotExist(err) {
		t.Fatal("initdb was invoked despite PG 19 scs=off pre-check rejection")
	}

	// 3) Embedded PG 19 passes --no-data-checksums to initdb and pre-creates safe non-system roles.
	resOK := v19.Verify(context.Background(), Input{
		CiphertextPath:            artPath,
		SHA256Hex:                 shaHex,
		Identity:                  id,
		ExpectedTables:            1,
		SourceMajor:               19,
		MinRestoreMajor:           19,
		ClientMajor:               19,
		StandardConformingStrings: "on",
		Roles:                     []string{"postgres", "verifier", "PUBLIC", "pg_monitor", "sb_verify_reader", "app_reader", "o'connor", "role$$dollar"},
	})
	if resOK.Status != StatusVerified {
		t.Fatalf("PG19 verify: status=%q detail=%q, want verified", resOK.Status, resOK.Detail)
	}
	initArgs, err := os.ReadFile(filepath.Join(marker19, "initdb.args"))
	if err != nil {
		t.Fatalf("initdb.args missing: %v", err)
	}
	if !strings.Contains(string(initArgs), "--no-data-checksums") {
		t.Fatalf("initdb on PG19 missing --no-data-checksums:\n%s", string(initArgs))
	}
	rolesSQL, err := os.ReadFile(filepath.Join(marker19, "roles.sql"))
	if err != nil {
		t.Fatalf("roles.sql missing: %v", err)
	}
	sqlStr := string(rolesSQL)
	if !strings.Contains(sqlStr, "'postgres'") || !strings.Contains(sqlStr, "app_reader") || !strings.Contains(sqlStr, "o''connor") || !strings.Contains(sqlStr, "role$$dollar") {
		t.Fatalf("expected postgres and non-system roles in precreate SQL: %s", sqlStr)
	}
	if strings.HasPrefix(sqlStr, "DO $$") {
		t.Fatalf("precreate SQL must use unique dollar-quote tag rather than fixed DO $$: %s", sqlStr)
	}
	for _, skip := range []string{"'verifier'", "'PUBLIC'", "'pg_monitor'", "'sb_verify_reader'"} {
		if strings.Contains(sqlStr, skip) {
			t.Fatalf("reserved/system role %s should have been skipped in precreate SQL: %s", skip, sqlStr)
		}
	}
}
