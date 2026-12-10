package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/jobs"
)

func TestTrustedProxiesRejectsSpoofedXFFFromUntrustedPeer(t *testing.T) {
	cfg := testConfig(t)
	// Configure an external trusted proxy range that does NOT include 127.0.0.1.
	cfg.TrustedProxies = "10.99.0.0/24"
	env := newTestEnvWithConfig(t, cfg)
	env.bootstrapAdmin(t)

	// Each bad login carries a distinct spoofed X-Forwarded-For, yet the direct
	// peer (127.0.0.1) is NOT in TrustedProxies, so the limiter must lock out
	// based on RemoteAddr rather than being bypassed.
	locked := false
	for i := 1; i <= 12; i++ {
		code, _ := postJSON(t, env, "/api/auth/login",
			map[string]any{"username": "admin", "password": "wrong-password-123"},
			map[string]string{"X-Forwarded-For": "203.0.113." + itoa(int64(i))})
		if code == http.StatusTooManyRequests {
			locked = true
			break
		}
	}
	if !locked {
		t.Fatal("spoofed X-Forwarded-For from untrusted peer bypassed login rate limit")
	}
}

func TestTrustedProxiesHonorsXFFFromTrustedPeer(t *testing.T) {
	cfg := testConfig(t)
	cfg.TrustedProxies = "127.0.0.0/8,::1/128"
	env := newTestEnvWithConfig(t, cfg)
	env.bootstrapAdmin(t)

	// Distinct client IPs forwarded by a trusted proxy get distinct buckets.
	for i := 1; i <= 8; i++ {
		code, _ := postJSON(t, env, "/api/auth/login",
			map[string]any{"username": "admin", "password": "wrong-password-123"},
			map[string]string{"X-Forwarded-For": "198.51.100." + itoa(int64(i))})
		if code == http.StatusTooManyRequests {
			t.Fatalf("trusted proxy client %d unexpectedly rate-limited", i)
		}
	}
}

func TestWebhookAndHeartbeatEncryptionMaskingAndTestByID(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)

	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/services/T00/B00/SECRET_TOKEN" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	secretHookURL := receiver.URL + "/services/T00/B00/SECRET_TOKEN"

	// Create webhook -> stored encrypted, returned masked.
	code, body := env.do7(t, http.MethodPost, "/api/webhooks",
		map[string]any{"name": "enc-ops", "url": secretHookURL, "events": []string{"backup_failed"}})
	if code != 201 {
		t.Fatalf("create webhook = %d (%v), want 201", code, body)
	}
	returnedURL, _ := body["url"].(string)
	if strings.Contains(returnedURL, "SECRET_TOKEN") || strings.Contains(returnedURL, crypto.SecretPrefix) {
		t.Fatalf("create webhook leaked raw or encrypted url: %q", returnedURL)
	}
	if !strings.HasSuffix(returnedURL, "/***") {
		t.Fatalf("expected masked url ending with /***, got %q", returnedURL)
	}
	rawID, ok := body["id"].(float64)
	if !ok {
		t.Fatalf("missing numeric id in response: %v", body)
	}
	hookID := int64(rawID)

	// Stored DB value must be encrypted and not contain the plaintext token.
	var storedURL string
	if err := env.store.DB.QueryRow(`SELECT url FROM webhooks WHERE id = ?`, hookID).Scan(&storedURL); err != nil {
		t.Fatal(err)
	}
	if !crypto.IsEncryptedSecret(storedURL) || strings.Contains(storedURL, "SECRET_TOKEN") {
		t.Fatalf("stored webhook url must be encrypted, got %q", storedURL)
	}

	// GET /api/webhooks returns masked url.
	code, listBody := getJSON(t, env, "/api/webhooks")
	if code != 200 {
		t.Fatalf("list webhooks = %d", code)
	}
	if strings.Contains(bodyToString(listBody), "SECRET_TOKEN") || strings.Contains(bodyToString(listBody), crypto.SecretPrefix) {
		t.Fatalf("list webhooks leaked raw or ciphertext url: %v", listBody)
	}

	// POST /api/webhooks/{id}/test decrypts stored URL and delivers successfully.
	code, testBody := env.do7(t, http.MethodPost, "/api/webhooks/"+itoa(hookID)+"/test", nil)
	if code != 200 {
		t.Fatalf("test webhook by id = %d (%v), want 200", code, testBody)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Heartbeat URL: PUT stores encrypted, returns masked; GET returns masked;
	// re-submitting the masked placeholder is rejected with 400.
	_, err := env.store.DB.Exec(`
		INSERT INTO databases (name, platform, env_tag, conn_encrypted, created_at, updated_at)
		VALUES ('enc-hb-db', 'generic', '', 'x', 0, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	var dbID int64
	if err := env.store.DB.QueryRow(`SELECT id FROM databases WHERE name='enc-hb-db'`).Scan(&dbID); err != nil {
		t.Fatal(err)
	}
	hbSample := "https://hc-ping.com/very-sample-uuid"
	code, schedBody := env.do7(t, http.MethodPut, "/api/databases/"+itoa(dbID)+"/schedule", map[string]any{
		"heartbeatUrl":         hbSample,
		"heartbeatPeriodHours": 24,
	})
	if code != 200 {
		t.Fatalf("put schedule = %d (%v), want 200", code, schedBody)
	}
	maskedHB, _ := schedBody["heartbeatUrl"].(string)
	if maskedHB != "https://hc-ping.com/***" {
		t.Fatalf("PUT schedule returned heartbeatUrl = %q, want https://hc-ping.com/***", maskedHB)
	}
	var storedHB string
	if err := env.store.DB.QueryRow(`SELECT heartbeat_url FROM databases WHERE id = ?`, dbID).Scan(&storedHB); err != nil {
		t.Fatal(err)
	}
	if !crypto.IsEncryptedSecret(storedHB) || strings.Contains(storedHB, "very-sample-uuid") {
		t.Fatalf("stored heartbeat_url must be encrypted, got %q", storedHB)
	}
	// Submitting the redacted value back must fail with 400 instead of corrupting DB.
	code, _ = env.do7(t, http.MethodPut, "/api/databases/"+itoa(dbID)+"/schedule", map[string]any{
		"heartbeatUrl":         maskedHB,
		"heartbeatPeriodHours": 24,
	})
	if code != 400 {
		t.Fatalf("submitting redacted heartbeatUrl = %d, want 400", code)
	}

	// Legacy plaintext migration encrypts plaintext rows and leaves "-" untouched.
	_, err = env.store.DB.Exec(`INSERT INTO webhooks (name, url, events, created_at) VALUES ('legacy', 'https://legacy.example/tok', 'backup_failed', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.store.DB.Exec(`INSERT INTO databases (name, platform, env_tag, conn_encrypted, heartbeat_url, created_at, updated_at) VALUES ('legacy-dash', 'generic', '', 'x', '-', 0, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	n, err := jobs.EncryptLegacyURLs(t.Context(), env.store.DB, env.srv.key)
	if err != nil || n != 1 {
		t.Fatalf("EncryptLegacyURLs = (%d, %v), want (1, nil)", n, err)
	}
	var dashVal string
	if err := env.store.DB.QueryRow(`SELECT heartbeat_url FROM databases WHERE name='legacy-dash'`).Scan(&dashVal); err != nil {
		t.Fatal(err)
	}
	if dashVal != "-" {
		t.Fatalf("disable marker '-' must not be encrypted, got %q", dashVal)
	}
}
