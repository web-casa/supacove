package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	"github.com/web-casa/supacove/backend/internal/verifier"
)

func doAuthReqWithBody(t *testing.T, env *testEnv, method, path string, payload any) (int, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		bodyReader = bytes.NewReader(b)
	}
	u, _ := url.Parse(env.base)
	var csrfVal string
	for _, c := range env.client.Jar.Cookies(u) {
		if c.Name == env.srv.csrfCookieName() {
			csrfVal = c.Value
		}
	}
	req, err := http.NewRequest(method, env.base+path, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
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

func postJSONWithBody(t *testing.T, env *testEnv, path string, payload any) (int, []byte) {
	return doAuthReqWithBody(t, env, http.MethodPost, path, payload)
}

func deleteReq(t *testing.T, env *testEnv, path string) (int, []byte) {
	return doAuthReqWithBody(t, env, http.MethodDelete, path, nil)
}

func testPGURI(user, pw, host, db string) string {
	return fmt.Sprintf("postgresql://%s:%s@%s:5432/%s?sslmode=require", user, pw, host, db)
}

func TestVerifyTargetsAndDatabaseVerifyConfigAPI(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)

	probeCalls := 0
	env.srv.probeVerifyTarget = func(_ context.Context, ci *pgclient.ConnInfo) (*verifier.ExternalProbeResult, error) {
		probeCalls++
		exts := []string{"pg_stat_statements", "postgis", "timescaledb", "vector"}
		if probeCalls >= 2 {
			exts = append(exts, "hll")
		}
		return &verifier.ExternalProbeResult{
			ServerVersion:     "PostgreSQL 18.2 on x86_64-pc-linux-gnu",
			ServerMajor:       18,
			ServerVersionNum:  180002,
			IsSuperuser:       true,
			CanCreateDB:       true,
			AvailableExtNames: exts,
		}, nil
	}

	// Seed an active managed database with a real encrypted URI so same-host
	// conflict detection exercises real decryption.
	managedURI := testPGURI("produser", "prodpass123", "198.51.100.10", "appdb")
	encManaged, err := crypto.Encrypt(env.srv.key, []byte(managedURI))
	if err != nil {
		t.Fatal(err)
	}
	res, err := env.store.DB.Exec(`
		INSERT INTO databases (name, platform, env_tag, conn_encrypted, server_version, sslmode, created_at, updated_at)
		VALUES ('prod-main', 'generic', 'prod', ?, 'PostgreSQL 18.0', 'require', 1, 1)`, encManaged)
	if err != nil {
		t.Fatal(err)
	}
	dbID, _ := res.LastInsertId()

	// 1) Initial list is empty.
	code, body := getRaw(t, env, "/api/verify-targets")
	if code != http.StatusOK {
		t.Fatalf("GET /api/verify-targets = %d: %s", code, body)
	}
	var listResp struct {
		Targets []map[string]any `json:"targets"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Targets) != 0 {
		t.Fatalf("expected 0 targets initially, got %d", len(listResp.Targets))
	}

	// 2) Missing acknowledgeDataCopy is refused with 400.
	code, body = postJSONWithBody(t, env, "/api/verify-targets", map[string]any{
		"name":                "staging-pg18",
		"connectionUri":       testPGURI("verifier", "supersecret99", "198.51.100.20", "postgres"),
		"acknowledgeDataCopy": false,
	})
	if code != http.StatusBadRequest || !strings.Contains(string(body), "data_copy_not_acknowledged") {
		t.Fatalf("expected 400 data_copy_not_acknowledged, got %d: %s", code, body)
	}

	// 3) Same-host conflict against managed DB is refused with 409 unless allowSameHost=true.
	code, body = postJSONWithBody(t, env, "/api/verify-targets", map[string]any{
		"name":                "same-host-bad",
		"connectionUri":       testPGURI("verifier", "secret", "198.51.100.10", "postgres"),
		"acknowledgeDataCopy": true,
	})
	if code != http.StatusConflict || !strings.Contains(string(body), "same_host_conflict") {
		t.Fatalf("expected 409 same_host_conflict, got %d: %s", code, body)
	}

	// 4) Valid external target succeeds and never leaks password.
	code, body = postJSONWithBody(t, env, "/api/verify-targets", map[string]any{
		"name":                "staging-pg18",
		"connectionUri":       testPGURI("verifier", "supersecret99", "198.51.100.20", "postgres"),
		"acknowledgeDataCopy": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /api/verify-targets = %d, want 201: %s", code, body)
	}
	if strings.Contains(string(body), "supersecret99") {
		t.Fatalf("password leaked in POST /api/verify-targets response: %s", body)
	}
	var created struct {
		ID            int64    `json:"id"`
		Name          string   `json:"name"`
		Host          string   `json:"host"`
		ServerMajor   int      `json:"serverMajor"`
		IsSuperuser   bool     `json:"isSuperuser"`
		AvailableExts []string `json:"availableExts"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == 0 || created.Host != "198.51.100.20" || created.ServerMajor != 18 || !created.IsSuperuser || len(created.AvailableExts) != 4 {
		t.Fatalf("unexpected created target: %+v", created)
	}

	// 5) Duplicate target name is rejected with 409.
	code, body = postJSONWithBody(t, env, "/api/verify-targets", map[string]any{
		"name":                "staging-pg18",
		"connectionUri":       testPGURI("verifier", "otherpass", "198.51.100.21", "postgres"),
		"acknowledgeDataCopy": true,
	})
	if code != http.StatusConflict {
		t.Fatalf("duplicate name = %d, want 409: %s", code, body)
	}

	// 6) Re-probe refreshes cached extension list.
	code, body = postJSONWithBody(t, env, fmt.Sprintf("/api/verify-targets/%d/test", created.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/verify-targets/%d/test = %d: %s", created.ID, code, body)
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if len(created.AvailableExts) != 5 {
		t.Fatalf("expected 5 refreshed extensions after test, got %v", created.AvailableExts)
	}

	// 7) Database verify-config defaults to auto/null, updates cleanly.
	code, body = getRaw(t, env, fmt.Sprintf("/api/databases/%d/verify-config", dbID))
	if code != http.StatusOK {
		t.Fatalf("GET verify-config = %d: %s", code, body)
	}
	var vcfg struct {
		Mode     string `json:"mode"`
		TargetID *int64 `json:"targetId"`
	}
	if err := json.Unmarshal(body, &vcfg); err != nil {
		t.Fatal(err)
	}
	if vcfg.Mode != "auto" || vcfg.TargetID != nil {
		t.Fatalf("initial verify-config = %+v, want auto/nil", vcfg)
	}

	code, body = putJSONWithBody(t, env, fmt.Sprintf("/api/databases/%d/verify-config", dbID), map[string]any{
		"mode":     "external",
		"targetId": created.ID,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT verify-config = %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &vcfg); err != nil {
		t.Fatal(err)
	}
	if vcfg.Mode != "external" || vcfg.TargetID == nil || *vcfg.TargetID != created.ID {
		t.Fatalf("updated verify-config = %+v", vcfg)
	}

	// 8) Deleting target while bound returns 409 in_use.
	code, body = deleteReq(t, env, fmt.Sprintf("/api/verify-targets/%d", created.ID))
	if code != http.StatusConflict || !strings.Contains(string(body), "in_use") {
		t.Fatalf("DELETE in-use verify target = %d, want 409 in_use: %s", code, body)
	}

	// 9) Unbind, delete target (204), and confirm name slot is reusable.
	code, body = putJSONWithBody(t, env, fmt.Sprintf("/api/databases/%d/verify-config", dbID), map[string]any{
		"mode":     "auto",
		"targetId": nil,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT unbind verify-config = %d: %s", code, body)
	}
	code, body = deleteReq(t, env, fmt.Sprintf("/api/verify-targets/%d", created.ID))
	if code != http.StatusNoContent {
		t.Fatalf("DELETE unbound verify target = %d, want 204: %s", code, body)
	}
	code, body = postJSONWithBody(t, env, "/api/verify-targets", map[string]any{
		"name":                "staging-pg18",
		"connectionUri":       testPGURI("verifier", "newpass", "198.51.100.22", "postgres"),
		"acknowledgeDataCopy": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("re-creating soft-deleted target name = %d, want 201: %s", code, body)
	}

	// 9b) CJK name with 40 runes (120 UTF-8 bytes) is accepted cleanly (Pi Review P1-3/P2-5).
	cjkName := strings.Repeat("外置验证实例测试名称", 4)
	code, body = postJSONWithBody(t, env, "/api/verify-targets", map[string]any{
		"name":                cjkName,
		"connectionUri":       testPGURI("verifier", "newpass", "198.51.100.23", "postgres"),
		"acknowledgeDataCopy": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("CJK 40-rune target name = %d, want 201: %s", code, body)
	}

	// 10) Verify report endpoint surfaces external mode, preloaded libraries, TimescaleDB hooks, and skipped checks.
	rep := &verifier.VerifyReport{
		Version:            1,
		TOCParsed:          true,
		TableCountBasis:    "toc_user_objects",
		VerifierMode:       "external",
		PreloadedLibraries: []string{"pg_cron", "pg_stat_statements"},
		TimescaleDBHooks:   true,
		ChecksSkipped:      []string{"acl"},
		Objects:            verifier.ObjectSummary{TablesExpected: 2, TablesRestored: 2},
		Rows:               verifier.RowSummary{TotalRestored: 42, ExactCountedTables: 2},
	}
	repBytes, err := verifier.MarshalReportBounded(rep, verifier.MaxReportBytes)
	if err != nil {
		t.Fatal(err)
	}
	jRes, err := env.store.DB.Exec(`
		INSERT INTO jobs (database_id, status, scheduled_at, created_at, verify_status, verify_tables, verify_rows, verify_profile, verify_report)
		VALUES (?, 'succeeded', 10, 10, 'verified', 2, 42, 'external:18 (staging-pg18)', ?)`, dbID, string(repBytes))
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jRes.LastInsertId()
	code, body = getRaw(t, env, fmt.Sprintf("/api/tasks/%d/verify-report", jobID))
	if code != http.StatusOK {
		t.Fatalf("GET verify-report = %d: %s", code, body)
	}
	var gotRep struct {
		VerifierMode       string   `json:"verifierMode"`
		PreloadedLibraries []string `json:"preloadedLibraries"`
		TimescaleDBHooks   bool     `json:"timescaledbHooks"`
		ChecksSkipped      []string `json:"checksSkipped"`
	}
	if err := json.Unmarshal(body, &gotRep); err != nil {
		t.Fatal(err)
	}
	if gotRep.VerifierMode != "external" || !gotRep.TimescaleDBHooks || len(gotRep.PreloadedLibraries) != 2 || len(gotRep.ChecksSkipped) != 1 || gotRep.ChecksSkipped[0] != "acl" {
		t.Fatalf("unexpected extended verify-report fields: %+v", gotRep)
	}
}
