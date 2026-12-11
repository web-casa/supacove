package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/jobs"
	"github.com/web-casa/supacove/backend/internal/storage"
	"golang.org/x/crypto/ssh"
)

type fakeNoPresignBackend struct {
	data   map[string]string
	sizeOv map[string]int64
	prefix string
}

func (f *fakeNoPresignBackend) Put(_ context.Context, key string, r io.Reader, _ int64) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.data[key] = string(b)
	return nil
}

func (f *fakeNoPresignBackend) Get(_ context.Context, key string) (io.ReadCloser, int64, error) {
	v, ok := f.data[key]
	if !ok {
		return nil, 0, io.EOF
	}
	sz := int64(len(v))
	if ov, exists := f.sizeOv[key]; exists {
		sz = ov
	}
	return io.NopCloser(strings.NewReader(v)), sz, nil
}

func (f *fakeNoPresignBackend) Delete(_ context.Context, key string) error {
	delete(f.data, key)
	return nil
}

func (f *fakeNoPresignBackend) List(_ context.Context, _ string) ([]storage.Object, error) {
	return nil, nil
}

func (f *fakeNoPresignBackend) Presign(_ context.Context, _ string, _ time.Duration) (string, error) {
	return "", storage.ErrPresignUnsupported
}

func (f *fakeNoPresignBackend) Prefix() string { return f.prefix }

func TestSFTPProbeSSRFAndSlowPath(t *testing.T) {
	if !isSlowOrStreamingPath(http.MethodPost, "/api/destinations") {
		t.Fatal("POST /api/destinations must be classified as slow path")
	}
	if !isSlowOrStreamingPath(http.MethodPost, "/api/destinations/probe/sftp") {
		t.Fatal("POST /api/destinations/probe/sftp must be classified as slow path")
	}
	if isSlowOrStreamingPath(http.MethodGet, "/api/destinations") {
		t.Fatal("GET /api/destinations should not be classified as slow path")
	}

	env := newTestEnv(t)
	env.bootstrapAdmin(t)
	csrf := map[string]string{csrfHeader: env.csrfToken(t)}

	// Missing CSRF token must be rejected with 403.
	code, _ := postJSON(t, env, "/api/destinations/probe/sftp", map[string]string{
		"endpoint": "169.254.169.254:22",
	})
	if code != http.StatusForbidden {
		t.Fatalf("missing CSRF probe = %d, want 403", code)
	}

	// SSRF cloud metadata host must be blocked with 400.
	code, m := postJSON(t, env, "/api/destinations/probe/sftp", map[string]string{
		"endpoint": "169.254.169.254:22",
	}, csrf)
	if code != http.StatusBadRequest {
		t.Fatalf("SSRF probe = %d (%v), want 400", code, m)
	}
}

func attachTestRunner(t *testing.T, env *testEnv) *jobs.Runner {
	t.Helper()
	staging := t.TempDir()
	runner := jobs.NewRunner(env.store, env.srv.key, staging, func(context.Context) (string, error) {
		return "", nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env.srv.SetRunner(runner, staging)
	t.Cleanup(runner.Stop)
	return runner
}

func TestRemoteProxyDownloadAndPresignUnsupported(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)
	runner := attachTestRunner(t, env)
	ctx := context.Background()

	fake := &fakeNoPresignBackend{
		data:   map[string]string{"backups/uuid-1.dump.age": "age-ciphertext-bytes"},
		sizeOv: map[string]int64{},
	}
	runner.SetBackendFactory(func(_ context.Context, _ *jobs.Destination) (storage.Backend, error) {
		return fake, nil
	})

	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKeyWithPassphrase(privKey, "test-key", []byte("top-secret-passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	pemKeyStr := string(pem.EncodeToMemory(pemBlock))

	destID, err := runner.CreateDestination(ctx, jobs.Destination{
		Name:                "nas-sftp",
		Platform:            storage.PlatformSFTP,
		Endpoint:            "127.0.0.1:2222",
		Bucket:              "/backups",
		AccessKey:           "alice",
		SecretKey:           pemKeyStr,
		Passphrase:          "top-secret-passphrase",
		AuthMode:            storage.AuthModePrivateKey,
		InsecureSkipHostKey: true,
		VerifyReadback:      true,
		KeepRemote:          5,
	}, false)
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	// Verify destination roundtrip preserves new columns & sbv2 secret envelope (including passphrase).
	gotDest, err := runner.GetDestination(ctx, destID)
	if err != nil {
		t.Fatalf("GetDestination: %v", err)
	}
	if gotDest.Platform != storage.PlatformSFTP || !gotDest.InsecureSkipHostKey || gotDest.Passphrase != "top-secret-passphrase" || gotDest.SecretKey != pemKeyStr {
		t.Fatalf("unexpected destination roundtrip: %+v", gotDest)
	}

	// Verify legacy raw secret_encrypted rows remain readable without migration.
	legacyEnc, err := crypto.Encrypt(env.srv.key, []byte("legacy-raw-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.DB.Exec(`
		INSERT INTO destinations (name, platform, endpoint, region, bucket, prefix, access_key, secret_encrypted, verify_readback, keep_remote, created_at, updated_at)
		VALUES ('legacy-s3', 's3', 'https://s3.example.com', 'us-east-1', 'bkt', '', 'ak', ?, 1, 7, 1, 1)`, legacyEnc); err != nil {
		t.Fatal(err)
	}
	var legacyID int64
	if err := env.store.DB.QueryRow(`SELECT id FROM destinations WHERE name = 'legacy-s3'`).Scan(&legacyID); err != nil {
		t.Fatal(err)
	}
	legacyDest, err := runner.GetDestination(ctx, legacyID)
	if err != nil || legacyDest.SecretKey != "legacy-raw-secret" || legacyDest.Passphrase != "" {
		t.Fatalf("legacy destination read = (%+v, %v), want legacy-raw-secret", legacyDest, err)
	}

	// Insert a remotely-committed job whose local artifact has already been pruned.
	if _, err := env.srv.store.DB.Exec(`
		INSERT INTO databases (id, name, platform, env_tag, conn_encrypted, created_at, updated_at)
		VALUES (1, 'db1', 'generic', 'prod', 'enc', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.srv.store.DB.Exec(`
		INSERT INTO jobs (id, database_id, status, artifact_path, artifact_size, destination_id, remote_state, remote_object_key, remote_manifest_key, scheduled_at, created_at)
		VALUES (7, 1, 'succeeded', '', 20, ?, 'committed', 'backups/uuid-1.dump.age', 'backups/uuid-1.manifest.json', 1, 1)`, destID); err != nil {
		t.Fatal(err)
	}

	// 1) /download-url returns 409 presign_unsupported.
	code, m := getJSON(t, env, "/api/tasks/7/download-url")
	if code != http.StatusConflict || m["code"] != "presign_unsupported" {
		t.Fatalf("GET /download-url = %d (%v), want 409 presign_unsupported", code, m)
	}

	// 2) /download streams ciphertext via proxy with exact Content-Length.
	resp, err := env.client.Get(env.base + "/api/tasks/7/download")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "age-ciphertext-bytes" {
		t.Fatalf("GET /download = %d %q", resp.StatusCode, string(body))
	}
	if resp.ContentLength != 20 {
		t.Fatalf("Content-Length = %d, want 20", resp.ContentLength)
	}

	// 3) Remote size mismatch returns 409 remote_object_mismatch.
	fake.sizeOv["backups/uuid-1.dump.age"] = 999
	code, m = getJSON(t, env, "/api/tasks/7/download")
	if code != http.StatusConflict || m["code"] != "remote_object_mismatch" {
		t.Fatalf("size mismatch GET /download = %d (%v), want 409 remote_object_mismatch", code, m)
	}

	// 4) Unknown remote size (-1) does NOT fabricate Content-Length from stale DB
	// artifact_size (20), so a differently-sized stream completes cleanly without
	// writing a mismatched Content-Length header.
	fake.data["backups/uuid-1.dump.age"] = "age-ciphertext-bytes-streamed"
	fake.sizeOv["backups/uuid-1.dump.age"] = -1
	resp, err = env.client.Get(env.base + "/api/tasks/7/download")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "age-ciphertext-bytes-streamed" {
		t.Fatalf("unknown remote size GET /download = %d hdr=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Length"), string(body))
	}
}
