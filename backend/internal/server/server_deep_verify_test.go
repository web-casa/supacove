package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/web-casa/supacove/backend/internal/verifier"
)

func getRaw(t *testing.T, env *testEnv, path string) (int, []byte) {
	t.Helper()
	resp, err := env.client.Get(env.base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestDeepVerifyChecksAndReportEndpoints(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)

	// Seed a database directly.
	res, err := env.store.DB.Exec(`
		INSERT INTO databases (name, platform, env_tag, conn_encrypted, server_version, sslmode, created_at, updated_at)
		VALUES ('prod-orders', 'generic', 'prod', 'enc:dummy', 'PostgreSQL 19.0', 'require', 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	dbID, _ := res.LastInsertId()

	// 1) Initial GET /api/databases/{id}/verify-checks returns empty list.
	code, body := getRaw(t, env, fmt.Sprintf("/api/databases/%d/verify-checks", dbID))
	if code != http.StatusOK {
		t.Fatalf("GET verify-checks = %d: %s", code, body)
	}
	var got struct {
		Checks []verifier.SQLCheck `json:"checks"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Checks) != 0 {
		t.Fatalf("initial checks = %v, want empty", got.Checks)
	}

	// 2) PUT rejects malicious/disallowed SQL with 400.
	code, body = putJSONWithBody(t, env, fmt.Sprintf("/api/databases/%d/verify-checks", dbID), map[string]any{
		"checks": []map[string]string{
			{"name": "evil", "expect": "truthy", "sql": "SELECT 1; DROP TABLE users"},
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("PUT malicious SQL = %d, want 400: %s", code, body)
	}

	// 3) PUT accepts valid read-only assertions and persists normalized list.
	code, body = putJSONWithBody(t, env, fmt.Sprintf("/api/databases/%d/verify-checks", dbID), map[string]any{
		"checks": []map[string]string{
			{"name": "orders non-empty", "expect": "truthy", "sql": "SELECT count(*) > 0 FROM public.orders;"},
			{"name": "no negative totals", "expect": "zero_rows", "sql": "SELECT id FROM public.orders WHERE total < 0"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT valid verify-checks = %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Checks) != 2 || got.Checks[0].SQL != "SELECT count(*) > 0 FROM public.orders" {
		t.Fatalf("saved checks = %+v", got.Checks)
	}

	// 4) Seed a verified job with structured report and verify both /tasks/{id} and /tasks/{id}/verify-report.
	rep := &verifier.VerifyReport{
		Version:         1,
		TOCParsed:       true,
		TableCountBasis: "toc_user_objects",
		Objects: verifier.ObjectSummary{
			TablesExpected: 4, TablesRestored: 4, PartitionedTables: 1,
			ViewsExpected: 1, ViewsRestored: 1, IndexesExpected: 2, IndexesRestored: 4,
		},
		Rows: verifier.RowSummary{TotalRestored: 850, ExactCountedTables: 3},
		Tables: []verifier.TableRowCheck{
			{Schema: "public", Name: "orders", RestoredRows: 500, CountMode: "exact", Status: "passed"},
		},
		SQLChecks: []verifier.SQLCheckResult{
			{Name: "orders non-empty", Expect: "truthy", Passed: true, DurationMs: 5, Detail: "1 row (t)"},
		},
	}
	repBytes, err := verifier.MarshalReportBounded(rep, verifier.MaxReportBytes)
	if err != nil {
		t.Fatal(err)
	}
	jRes, err := env.store.DB.Exec(`
		INSERT INTO jobs (database_id, status, scheduled_at, created_at, verify_status, verify_tables, verify_rows, verify_profile, verify_report)
		VALUES (?, 'succeeded', 10, 10, 'verified', 4, 850, 'embedded-local:19.0', ?)`, dbID, string(repBytes))
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jRes.LastInsertId()

	// Task DTO exposes lightweight verifyRows + hasVerifyReport.
	code, body = getRaw(t, env, fmt.Sprintf("/api/tasks/%d", jobID))
	if code != http.StatusOK {
		t.Fatalf("GET task = %d: %s", code, body)
	}
	var taskResp struct {
		VerifyRows      int64 `json:"verifyRows"`
		HasVerifyReport bool  `json:"hasVerifyReport"`
	}
	if err := json.Unmarshal(body, &taskResp); err != nil {
		t.Fatal(err)
	}
	if taskResp.VerifyRows != 850 || !taskResp.HasVerifyReport {
		t.Fatalf("task DTO = %+v, want verifyRows=850 hasVerifyReport=true", taskResp)
	}

	// Dedicated report endpoint returns full structured VerifyReport.
	code, body = getRaw(t, env, fmt.Sprintf("/api/tasks/%d/verify-report", jobID))
	if code != http.StatusOK {
		t.Fatalf("GET verify-report = %d: %s", code, body)
	}
	var repResp verifier.VerifyReport
	if err := json.Unmarshal(body, &repResp); err != nil {
		t.Fatal(err)
	}
	if !repResp.TOCParsed || repResp.Rows.TotalRestored != 850 || len(repResp.SQLChecks) != 1 {
		t.Fatalf("unexpected verify report payload: %+v", repResp)
	}

	// Unknown task returns 404.
	code, _ = getRaw(t, env, "/api/tasks/999999/verify-report")
	if code != http.StatusNotFound {
		t.Fatalf("GET unknown verify-report = %d, want 404", code)
	}
}
