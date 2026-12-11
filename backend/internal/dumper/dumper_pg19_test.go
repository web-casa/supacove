package dumper

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/pgclient"
)

func TestPG19DumpFlagsAndMetadata(t *testing.T) {
	_, rcp, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	staging := t.TempDir()
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")

	script := `#!/bin/sh
case "$1" in
  --version) echo "pg_dump (PostgreSQL) 19.0"; exit 0 ;;
esac
printf '%s\n' "$@" > "` + argsFile + `"
printf 'PGDMP-FAKE-PG19'
`
	if err := os.WriteFile(filepath.Join(binDir, "pg_dump"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		StagingDir:     staging,
		BinDirOverride: binDir,
		DumpCompress:   "zstd:level=3,long",
		DumpStatistics: true,
	}
	ci, err := pgclient.ParseURI("postgres://user:pass@127.0.0.1:5432/appdb?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}

	// PG 19 server: both --compress and --statistics and --no-password must be passed.
	res, err := cfg.Run(context.Background(), 101, Target{
		Conn:                      ci,
		ServerMajor:               19,
		Recipient:                 rcp,
		StandardConformingStrings: "on",
	})
	if err != nil {
		t.Fatalf("Run PG19: %v", err)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	argsText := string(rawArgs)
	for _, want := range []string{"--format=custom", "--no-password", "--compress=zstd:level=3,long", "--statistics"} {
		if !strings.Contains(argsText, want) {
			t.Errorf("pg_dump args missing %q:\n%s", want, argsText)
		}
	}
	if res.Compression != "zstd:level=3,long" || !res.IncludeStatistics || res.MinRestoreMajor != 19 || res.MinTargetMajor != 19 {
		t.Fatalf("unexpected PG19 result metadata: %+v", res)
	}

	// PG 17 server with DumpStatistics=true: --statistics MUST NOT be passed (PG < 18).
	res17, err := cfg.Run(context.Background(), 102, Target{
		Conn:                      ci,
		ServerMajor:               17,
		Recipient:                 rcp,
		StandardConformingStrings: "on",
	})
	if err != nil {
		t.Fatalf("Run PG17: %v", err)
	}
	rawArgs17, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawArgs17), "--statistics") {
		t.Fatalf("pg_dump must not pass --statistics for PG 17 server:\n%s", string(rawArgs17))
	}
	if res17.IncludeStatistics {
		t.Fatalf("IncludeStatistics = true for PG 17, want false")
	}
}

func TestClassifyDumpFailureCompression(t *testing.T) {
	if got := classifyDumpFailure("pg_dump: error: this build does not support compression with zstd"); got != pgclient.ClassClientVer {
		t.Fatalf("got %q, want %q", got, pgclient.ClassClientVer)
	}
	if got := classifyDumpFailure("pg_dump: error: invalid compression specification"); got != pgclient.ClassClientVer {
		t.Fatalf("got %q, want %q", got, pgclient.ClassClientVer)
	}
}
