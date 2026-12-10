package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestCSRFLegacyV1AcceptedAndUpgradedByMe(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)

	u, _ := url.Parse(env.base)
	var sessionRaw, csrfVal string
	for _, c := range env.client.Jar.Cookies(u) {
		switch c.Name {
		case env.srv.sessionCookieName():
			sessionRaw = c.Value
		case env.srv.csrfCookieName():
			csrfVal = c.Value
		}
	}
	if !strings.HasPrefix(csrfVal, "v2.") {
		t.Fatalf("expected v2 CSRF cookie, got %q", csrfVal)
	}

	// Simulate an active pre-upgrade browser sending its legacy v1 CSRF token
	// on a mutation (e.g. POST /api/webhooks with bad input -> reaches handler
	// instead of 403 csrf).
	legacyTok := env.srv.legacyCSRFToken(sessionRaw)
	req, _ := http.NewRequest(http.MethodPost, env.base+"/api/webhooks", bytes.NewReader([]byte(`{"name":"","url":"ftp://bad"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", env.base)
	req.Header.Set(csrfHeader, legacyTok)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Fatal("legacy v1 CSRF token was rejected with 403 during upgrade transition")
	}

	// Overwrite cookie with legacy token, then call GET /api/auth/me and verify
	// it refreshes the CSRF cookie to v2.
	env.client.Jar.SetCookies(u, []*http.Cookie{{Name: env.srv.csrfCookieName(), Value: legacyTok, Path: "/"}})
	code, _ := getJSON(t, env, "/api/auth/me")
	if code != http.StatusOK {
		t.Fatalf("GET /api/auth/me = %d, want 200", code)
	}
	for _, c := range env.client.Jar.Cookies(u) {
		if c.Name == env.srv.csrfCookieName() && !strings.HasPrefix(c.Value, "v2.") {
			t.Fatalf("expected GET /api/auth/me to upgrade CSRF cookie to v2., got %q", c.Value)
		}
	}
}

func TestIPv6SubnetRateLimitAggregation(t *testing.T) {
	cfg := testConfig(t)
	cfg.TrustedProxies = "127.0.0.0/8,::1/128"
	env := newTestEnvWithConfig(t, cfg)
	env.bootstrapAdmin(t)

	// Two distinct host addresses inside the same /64 must share one bucket.
	locked := false
	for i := 1; i <= 12; i++ {
		code, _ := postJSON(t, env, "/api/auth/login",
			map[string]any{"username": "admin", "password": "wrong-password-123"},
			map[string]string{"X-Forwarded-For": "2001:db8:abcd:1::" + itoa(int64(i))})
		if code == http.StatusTooManyRequests {
			locked = true
			break
		}
	}
	if !locked {
		t.Fatal("distinct IPv6 addresses in the same /64 bypassed login lockout")
	}
}

func TestCreateDatabaseValidationAndOverviewScheduleDue(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)

	// Invalid platform rejected with 400.
	code, _ := env.do7(t, http.MethodPost, "/api/databases", map[string]any{
		"name":          "bad-plat",
		"platform":      "oracle",
		"connectionUri": "postgres://u@127.0.0.1:5432/db?sslmode=disable",
	})
	if code != 400 {
		t.Fatalf("invalid platform status = %d, want 400", code)
	}
	// Control character in database name rejected with 400.
	code, _ = env.do7(t, http.MethodPost, "/api/databases", map[string]any{
		"name":          "bad\tname",
		"connectionUri": "postgres://u@127.0.0.1:5432/db?sslmode=disable",
	})
	if code != 400 {
		t.Fatalf("control-char name status = %d, want 400", code)
	}

	// Seed a database with an overdue cron cursor and verify GET /api/overview
	// returns scheduleDue: true.
	if _, err := env.store.DB.Exec(`
		INSERT INTO databases (name, platform, env_tag, conn_encrypted, cron_expr, cron_tz, last_scheduled_at, created_at, updated_at)
		VALUES ('due-db', 'generic', '', 'x', '0 3 * * *', 'UTC', 1000, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, env.base+"/api/overview", nil)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ov struct {
		Databases []struct {
			Name        string `json:"name"`
			ScheduleDue *bool  `json:"scheduleDue"`
		} `json:"databases"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ov); err != nil {
		t.Fatal(err)
	}
	if len(ov.Databases) != 1 || ov.Databases[0].ScheduleDue == nil || !*ov.Databases[0].ScheduleDue {
		t.Fatalf("expected scheduleDue=true for overdue db, got %+v", ov.Databases)
	}
}

func TestHeadPublicProbesAndRedactedWebhookRejected(t *testing.T) {
	env := newTestEnv(t)

	// Unauthenticated HEAD probes on /api/healthz and /api/ready must succeed (200).
	anon := &http.Client{}
	for _, p := range []string{"/api/healthz", "/api/ready"} {
		req, _ := http.NewRequest(http.MethodHead, env.base+p, nil)
		resp, err := anon.Do(req)
		if err != nil {
			t.Fatalf("HEAD %s failed: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("HEAD %s status = %d, want 200", p, resp.StatusCode)
		}
	}

	env.bootstrapAdmin(t)
	// Redacted placeholder URLs must be rejected with 400 on webhook create & test.
	code, _ := env.do7(t, http.MethodPost, "/api/webhooks", map[string]any{
		"name":   "masked-hook",
		"url":    "https://hooks.example.com/***",
		"events": []string{"backup_failed"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("POST /api/webhooks with redacted URL status = %d, want 400", code)
	}
	code, _ = env.do7(t, http.MethodPost, "/api/webhooks/test", map[string]any{
		"name":   "masked-test",
		"url":    "https://hooks.example.com/***",
		"events": []string{"backup_failed"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("POST /api/webhooks/test with redacted URL status = %d, want 400", code)
	}
}
