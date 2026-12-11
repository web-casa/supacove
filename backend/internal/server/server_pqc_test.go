package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/web-casa/supacove/backend/internal/agekey"
)

func putJSONWithBody(t *testing.T, env *testEnv, path string, payload any) (int, []byte) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(env.base)
	var csrfVal string
	for _, c := range env.client.Jar.Cookies(u) {
		if c.Name == env.srv.csrfCookieName() {
			csrfVal = c.Value
		}
	}
	req, err := http.NewRequest(http.MethodPut, env.base+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", env.base)
	req.Header.Set(csrfHeader, csrfVal)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// TestPutAgeRecipientPostQuantumRoundtrip verifies Codex P1 #2 and #4:
// a full 1,959-char ML-KEM-768+X25519 recipient round-trips through HTTP PUT,
// SQLite settings persistence, and HTTP GET; classic X25519 still works;
// overlong, malformed, multiline, and mis-pasted private keys are rejected
// with 400 and NEVER echoed back in the response.
func TestPutAgeRecipientPostQuantumRoundtrip(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)

	pqID, pqRcp, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if len(pqRcp) < 1900 {
		t.Fatalf("expected ~1959-char PQ recipient, got %d", len(pqRcp))
	}

	code, body := putJSONWithBody(t, env, "/api/age/recipient", map[string]string{"recipient": pqRcp})
	if code != http.StatusOK {
		t.Fatalf("PUT PQ recipient = %d: %s", code, body)
	}
	var st struct {
		Configured bool   `json:"configured"`
		Recipient  string `json:"recipient"`
		KeyID      string `json:"keyId"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Configured || st.Recipient != pqRcp || st.KeyID != agekey.Fingerprint(pqRcp) {
		t.Fatalf("PUT PQ response mismatch: configured=%v rcpLen=%d keyId=%s", st.Configured, len(st.Recipient), st.KeyID)
	}

	// Read back via GET /api/age/status (persisted in SQLite settings).
	gCode, gMap := getJSON(t, env, "/api/age/status")
	if gCode != http.StatusOK || gMap["recipient"] != pqRcp || gMap["keyId"] != agekey.Fingerprint(pqRcp) {
		t.Fatalf("GET /api/age/status mismatch: code=%d rcpMatch=%v", gCode, gMap["recipient"] == pqRcp)
	}

	// Classic X25519 recipient still accepted seamlessly.
	_, classicRcp, err := agekey.GenerateClassic()
	if err != nil {
		t.Fatal(err)
	}
	cCode, cBody := putJSONWithBody(t, env, "/api/age/recipient", map[string]string{"recipient": classicRcp})
	if cCode != http.StatusOK {
		t.Fatalf("PUT classic recipient = %d: %s", cCode, cBody)
	}

	badLast := "z"
	if strings.HasSuffix(pqRcp, "z") {
		badLast = "q"
	}
	// Rejections: mis-pasted PQ private key must return 400 and NEVER echo.
	for _, tc := range []struct {
		name string
		val  string
	}{
		{"mis-pasted-pq-private-key", pqID},
		{"too-long", "age1pq1" + strings.Repeat("a", agekey.MaxRecipientLen)},
		{"multiline", pqRcp + "\n" + classicRcp},
		{"bad-checksum", pqRcp[:len(pqRcp)-1] + badLast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rCode, rBody := putJSONWithBody(t, env, "/api/age/recipient", map[string]string{"recipient": tc.val})
			if rCode != http.StatusBadRequest {
				t.Fatalf("%s: got %d, want 400: %s", tc.name, rCode, rBody)
			}
			if strings.Contains(string(rBody), "AGE-SECRET-KEY-") || strings.Contains(string(rBody), pqID[:24]) {
				t.Fatalf("%s: response leaked private key material: %s", tc.name, rBody)
			}
		})
	}
}
