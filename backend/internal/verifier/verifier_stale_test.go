package verifier

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPostmasterPresentDistinguishesStaleESRCHFromFreshOrEmpty(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "postmaster.pid")

	// Empty pid file (half-written startup window): conservative true even if old.
	if err := os.WriteFile(pidFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Minute)
	if err := os.Chtimes(pidFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if !postmasterPresent(dir) {
		t.Fatal("empty postmaster.pid must be treated conservatively as present")
	}

	// Fresh lock file with a non-existent PID (within stalePIDGrace): still conservative true.
	if err := os.WriteFile(pidFile, []byte("99999999\n/data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !postmasterPresent(dir) {
		t.Fatal("fresh postmaster.pid within grace window must be treated as present")
	}

	// Old lock file with a non-existent PID (ESRCH): classified as stale (false).
	if err := os.Chtimes(pidFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if postmasterPresent(dir) {
		t.Fatal("aged postmaster.pid with dead PID (ESRCH) must be classified as stale")
	}
}
