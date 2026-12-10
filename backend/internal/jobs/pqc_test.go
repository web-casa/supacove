package jobs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/config"
	"github.com/web-casa/supacove/backend/internal/db"
	"github.com/web-casa/supacove/backend/internal/manifest"
	"github.com/web-casa/supacove/backend/internal/pgclient"
)

// TestBackfillRecoveryKitsUsesManifestRecipient verifies Codex P0 #1:
// recovery kit backfill MUST classify encryption from EACH backup's own
// manifest (m.Archive.Encryption.Recipient), NEVER from the instance's current
// global recipient, and MUST mark manifests missing recipient as unknown.
func TestBackfillRecoveryKitsUsesManifestRecipient(t *testing.T) {
	dataDir := t.TempDir()
	key, err := config.LoadOrCreateSecret(filepath.Join(dataDir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	_, pqRcp, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	_, classicRcp, err := agekey.GenerateClassic()
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an instance whose CURRENT global recipient was rotated to classic
	// after historical PQ backups existed. Backfill must STILL emit the PQ gate
	// for the PQ manifest, classic for the classic manifest, and unknown for a
	// legacy manifest lacking recipient.
	r := NewRunner(store, key, filepath.Join(dataDir, "staging"), func(context.Context) (string, error) {
		return classicRcp, nil
	}, discardLogger())

	dbID := insertCanaryDatabase(t, r, "pqc-backfill-db", "")

	type tc struct {
		name      string
		recipient string
		wantHas   []string
		wantNo    []string
	}
	cases := []tc{
		{
			name:      "pq-manifest",
			recipient: pqRcp,
			wantHas:   []string{"ML-KEM-768 + X25519", "AGE_TOO_OLD"},
		},
		{
			name:      "classic-manifest",
			recipient: classicRcp,
			wantHas:   []string{"X25519 (classic"},
			wantNo:    []string{"AGE_TOO_OLD"},
		},
		{
			name:      "legacy-empty-recipient",
			recipient: "",
			wantHas:   []string{"Encryption:  unknown"},
			wantNo:    []string{"AGE_TOO_OLD", "X25519 (classic"},
		},
	}

	jobIDs := make(map[string]int64, len(cases))
	for _, c := range cases {
		mPath := filepath.Join(r.stagingDir, c.name+".manifest.json")
		m := &manifest.Manifest{
			BackupID: c.name,
			Archive: manifest.Archive{
				FileName: c.name + ".dump.age",
				SHA256:   strings.Repeat("a", 64),
				Encryption: manifest.Encryption{
					Type:      "age",
					KeyID:     agekey.Fingerprint(c.recipient),
					Recipient: c.recipient,
				},
			},
		}
		mb, merr := manifest.Marshal(m)
		if merr != nil {
			t.Fatal(merr)
		}
		if err := os.MkdirAll(r.stagingDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := durableWriteFile(mPath, mb); err != nil {
			t.Fatal(err)
		}
		var jid int64
		if err := store.DB.QueryRow(`
			INSERT INTO jobs (database_id, status, scheduled_at, created_at, manifest_path, platform, recovery_kit_path)
			VALUES (?, 'succeeded', 0, 0, ?, 'generic', '') RETURNING id`, dbID, mPath).Scan(&jid); err != nil {
			t.Fatal(err)
		}
		jobIDs[c.name] = jid
	}

	r.BackfillRecoveryKits(context.Background())

	for _, c := range cases {
		var kitPath string
		if err := store.DB.QueryRow(`SELECT recovery_kit_path FROM jobs WHERE id = ?`, jobIDs[c.name]).Scan(&kitPath); err != nil {
			t.Fatal(err)
		}
		if kitPath == "" {
			t.Fatalf("%s: recovery_kit_path empty after backfill", c.name)
		}
		b, err := os.ReadFile(kitPath)
		if err != nil {
			t.Fatalf("%s: read kit: %v", c.name, err)
		}
		script := string(b)
		for _, want := range c.wantHas {
			if !strings.Contains(script, want) {
				t.Errorf("%s: backfilled kit missing %q", c.name, want)
			}
		}
		for _, bad := range c.wantNo {
			if strings.Contains(script, bad) {
				t.Errorf("%s: backfilled kit unexpectedly contains %q", c.name, bad)
			}
		}
	}
}

// TestVerifyIdentityNeverLeaks verifies Codex P1 #4: real generated PQ and
// classic age private keys (with comments, truncated, or embedded in verifier
// errors before 2000-char truncation) are scrubbed before storage.
func TestVerifyIdentityNeverLeaks(t *testing.T) {
	pqID, _, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	classicID, _, err := agekey.GenerateClassic()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"pq-hybrid", pqID},
		{"classic-x25519", classicID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			key, err := config.LoadOrCreateSecret(filepath.Join(dataDir, "secret.key"))
			if err != nil {
				t.Fatal(err)
			}
			store, err := db.Open(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			if err := store.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			r := newRunnerForCanary(store, key, filepath.Join(dataDir, "staging"), discardLogger())
			r.SetVerifyIdentity("# offline identity comment\n" + tc.raw)

			dbID := insertCanaryDatabase(t, r, "id-leak-"+tc.name, "")
			var jobID int64
			if err := store.DB.QueryRow(`
				INSERT INTO jobs (database_id, status, scheduled_at, created_at)
				VALUES (?, 'succeeded', 0, 0) RETURNING id`, dbID).Scan(&jobID); err != nil {
				t.Fatal(err)
			}

			// Simulate a verifier error that contains both the full identity
			// near the 2000-byte truncation boundary AND a truncated prefix.
			rawMsg := strings.Repeat("x", 1950) + " age decrypt failed with " + tc.raw + " and truncated " + tc.raw[:36]
			r.finishVerification(jobID, "failed", rawMsg, r.verifyRedactor(pgclientSanitize), nil)

			var stored string
			if err := store.DB.QueryRow(`SELECT verify_detail FROM jobs WHERE id = ?`, jobID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(stored, tc.raw) || strings.Contains(stored, tc.raw[:28]) || strings.Contains(stored, "AGE-SECRET-KEY-") {
				t.Fatalf("LEAK: private key fragment persisted in verify_detail: %q", stored[max(0, len(stored)-120):])
			}
			if !strings.Contains(stored, "[REDACTED]") {
				t.Fatalf("expected redaction marker in verify_detail tail: %q", stored[max(0, len(stored)-80):])
			}

			// Direct SanitizeMessage check without knownSecrets list.
			san := pgclient.SanitizeMessage("bad key: " + tc.raw + " (trailing)")
			if strings.Contains(san, "AGE-SECRET-KEY-") || strings.Contains(san, tc.raw[20:36]) {
				t.Fatalf("SanitizeMessage failed to scrub age private key: %q", san)
			}
		})
	}
}
