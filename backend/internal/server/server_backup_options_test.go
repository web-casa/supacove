package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupOptionsAndGlobalsDownloadAPI(t *testing.T) {
	env := newTestEnv(t)
	env.bootstrapAdmin(t)
	attachTestRunner(t, env)

	// Insert a dummy database row directly for API contract testing.
	res, err := env.srv.store.DB.Exec(`
		INSERT INTO databases (name, platform, env_tag, conn_encrypted, sslmode, created_at, updated_at)
		VALUES ('prod-ha', 'generic', 'prod', 'enc', 'require', 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	dbID, _ := res.LastInsertId()

	// 1) GET defaults.
	code, body := doAuthReqWithBody(t, env, http.MethodGet, fmt.Sprintf("/api/databases/%d/backup-options", dbID), nil)
	if code != http.StatusOK {
		t.Fatalf("GET backup-options = %d: %s", code, body)
	}
	var opts struct {
		IncludeSchemas   []string `json:"includeSchemas"`
		ExcludeSchemas   []string `json:"excludeSchemas"`
		ExcludeTableData []string `json:"excludeTableData"`
		IncludeGlobals   bool     `json:"includeGlobals"`
		DumpJobs         int      `json:"dumpJobs"`
		RestoreJobs      int      `json:"restoreJobs"`
	}
	if err := json.Unmarshal(body, &opts); err != nil {
		t.Fatal(err)
	}
	if opts.DumpJobs != 1 || opts.RestoreJobs != 1 || opts.IncludeGlobals {
		t.Fatalf("unexpected defaults: %+v", opts)
	}

	// 2) Reject invalid schema / overlap / jobs > 8.
	code, _ = doAuthReqWithBody(t, env, http.MethodPut, fmt.Sprintf("/api/databases/%d/backup-options", dbID), map[string]any{
		"includeSchemas":   []string{"Public"},
		"excludeSchemas":   []string{},
		"excludeTableData": []string{},
		"includeGlobals":   false,
		"dumpJobs":         1,
		"restoreJobs":      1,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for uppercase schema, got %d", code)
	}

	// 3) Save valid backup options.
	code, body = doAuthReqWithBody(t, env, http.MethodPut, fmt.Sprintf("/api/databases/%d/backup-options", dbID), map[string]any{
		"includeSchemas":   []string{"public", "billing"},
		"excludeSchemas":   []string{"tmp_scratch"},
		"excludeTableData": []string{"public.audit_logs"},
		"includeGlobals":   true,
		"dumpJobs":         4,
		"restoreJobs":      2,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT backup-options = %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &opts); err != nil {
		t.Fatal(err)
	}
	if !opts.IncludeGlobals || opts.DumpJobs != 4 || opts.RestoreJobs != 2 || len(opts.IncludeSchemas) != 2 {
		t.Fatalf("unexpected saved options: %+v", opts)
	}

	// 4) Download .dir.tar.age and companion .globals.sql.age.
	dirArt := filepath.Join(env.srv.stagingDir, "backup-job42.dir.tar.age")
	globArt := filepath.Join(env.srv.stagingDir, "backup-job42.globals.sql.age")
	if err := os.WriteFile(dirArt, []byte("DIR-TAR-CIPHER"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(globArt, []byte("GLOBALS-CIPHER"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = env.srv.store.DB.Exec(`
		INSERT INTO jobs (id, database_id, status, attempt, artifact_path, artifact_size, archive_format, dump_jobs, globals_path, globals_size, scheduled_at, created_at)
		VALUES (42, ?, 'succeeded', 1, ?, 14, 'directory_tar', 4, ?, 14, 1, 1)`, dbID, dirArt, globArt)
	if err != nil {
		t.Fatal(err)
	}

	// Check Task JSON exposes archiveFormat, dumpJobs, hasGlobals.
	code, body = doAuthReqWithBody(t, env, http.MethodGet, "/api/tasks/42", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/tasks/42 = %d: %s", code, body)
	}
	if !strings.Contains(string(body), `"archiveFormat":"directory_tar"`) ||
		!strings.Contains(string(body), `"dumpJobs":4`) ||
		!strings.Contains(string(body), `"hasGlobals":true`) {
		t.Fatalf("task payload missing v0.5.1 fields: %s", body)
	}

	// Check /api/tasks/42/download returns .dir.tar.age Content-Disposition.
	resp, err := env.client.Get(env.base + "/api/tasks/42/download")
	if err != nil {
		t.Fatal(err)
	}
	dlBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(dlBytes) != "DIR-TAR-CIPHER" {
		t.Fatalf("download = %d %q", resp.StatusCode, string(dlBytes))
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "backup-job42.dir.tar.age") {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}

	// Check /api/tasks/42/globals returns .globals.sql.age.
	resp, err = env.client.Get(env.base + "/api/tasks/42/globals")
	if err != nil {
		t.Fatal(err)
	}
	gBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gBytes) != "GLOBALS-CIPHER" {
		t.Fatalf("globals download = %d %q", resp.StatusCode, string(gBytes))
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "backup-job42.globals.sql.age") {
		t.Fatalf("unexpected globals Content-Disposition: %q", cd)
	}
}
