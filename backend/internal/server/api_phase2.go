package server

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/api"
	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/i18n"
	"github.com/web-casa/supacove/backend/internal/jobs"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	platformpkg "github.com/web-casa/supacove/backend/internal/platform"
	"github.com/web-casa/supacove/backend/internal/redact"
	"github.com/web-casa/supacove/backend/internal/verifier"
)

// Phase 2 API surface: age status/recipient, database registrations,
// backup triggers and task inspection. All of these sit behind the
// authenticated guard (default-deny).

// ---- age (protocol B) ----

func (a *apiService) ageStatus(ctx context.Context) (api.AgeStatus, error) {
	recipient, err := a.srv.recipientFor(ctx)
	if err != nil {
		return api.AgeStatus{}, err
	}
	if recipient == "" {
		return api.AgeStatus{Configured: false}, nil
	}
	fingerprint := agekey.Fingerprint(recipient)
	return api.AgeStatus{
		Configured: true,
		Recipient:  &recipient,
		KeyId:      &fingerprint,
	}, nil
}

func (a *apiService) GetAgeStatus(ctx context.Context, _ api.GetAgeStatusRequestObject) (api.GetAgeStatusResponseObject, error) {
	st, err := a.ageStatus(ctx)
	if err != nil {
		a.srv.log.Error("age status", "err", err)
		return api.GetAgeStatus500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetAgeStatus200JSONResponse(st), nil
}

func (a *apiService) PutAgeRecipient(ctx context.Context, request api.PutAgeRecipientRequestObject) (api.PutAgeRecipientResponseObject, error) {
	body := request.Body
	if body == nil || len(body.Recipient) < 20 {
		return api.PutAgeRecipient400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "recipient is required", "recipient 为必填项")}, nil
	}
	rcp := strings.TrimSpace(body.Recipient)
	if len(rcp) > agekey.MaxRecipientLen {
		return api.PutAgeRecipient400JSONResponse{Code: "invalid_recipient",
			Message: i18n.T(ctx, "age recipient exceeds maximum length", "age recipient 长度超过上限")}, nil
	}
	// Validate by parsing and confirming it is a supported age recipient
	// (classic X25519 age1… or post-quantum hybrid ML-KEM-768+X25519 age1pq1…).
	// Deliberately fixed-text error so a mis-pasted private key is never echoed.
	if _, err := agekey.ParseRecipient(rcp); err != nil {
		return api.PutAgeRecipient400JSONResponse{Code: "invalid_recipient",
			Message: i18n.T(ctx, "not a valid age recipient (expected age1… or age1pq1…)", "不是有效的 age recipient（应为 age1… 或 age1pq1…）")}, nil
	}
	if err := a.srv.storeRecipient(ctx, rcp); err != nil {
		a.srv.log.Error("store recipient", "err", err)
		return api.PutAgeRecipient500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	a.srv.log.Info("age recipient configured", "key_id", agekey.Fingerprint(rcp), "algorithm", agekey.Algorithm(rcp))
	st, err := a.ageStatus(ctx)
	if err != nil {
		a.srv.log.Error("age status after put", "err", err)
		return api.PutAgeRecipient500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.PutAgeRecipient200JSONResponse(st), nil
}

// ---- databases ----

func (a *apiService) ListDatabases(ctx context.Context, _ api.ListDatabasesRequestObject) (api.ListDatabasesResponseObject, error) {
	dbs, err := jobs.ListDatabases(a.srv.store.DB)
	if err != nil {
		a.srv.log.Error("list databases", "err", err)
		return api.ListDatabases500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	out := make([]api.Database, 0, len(dbs))
	for _, d := range dbs {
		out = append(out, a.dbToAPI(d, i18n.FromContext(ctx)))
	}
	return api.ListDatabases200JSONResponse{Databases: out}, nil
}

func (a *apiService) CreateDatabase(ctx context.Context, request api.CreateDatabaseRequestObject) (api.CreateDatabaseResponseObject, error) {
	body := request.Body
	if body == nil || strings.TrimSpace(body.Name) == "" || body.ConnectionUri == "" {
		return api.CreateDatabase400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "name and connectionUri are required", "name 和 connectionUri 为必填项")}, nil
	}
	name := strings.TrimSpace(body.Name)
	if utf8.RuneCountInString(name) > 100 {
		return api.CreateDatabase400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "name must be at most 100 characters", "name 不能超过 100 个字符")}, nil
	}
	if hasControlChar(name) {
		return api.CreateDatabase400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "name must not contain control characters", "name 不能包含控制字符")}, nil
	}
	platform := "generic"
	if body.Platform != nil {
		platform = string(*body.Platform)
	}
	switch platform {
	case "supabase", "neon", "railway", "generic":
	default:
		return api.CreateDatabase400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "platform must be one of supabase, neon, railway, generic", "platform 必须为 supabase、neon、railway 或 generic 之一")}, nil
	}
	envTag := envTagOrEmpty(body.EnvTag)
	if utf8.RuneCountInString(envTag) > 64 || hasControlChar(envTag) {
		return api.CreateDatabase400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "envTag must be at most 64 printable characters", "envTag 最多 64 个可见字符")}, nil
	}

	if len(body.ConnectionUri) > 2048 {
		return api.CreateDatabase400JSONResponse{Code: "invalid_request",
			Message: i18n.T(ctx, "connectionUri must be at most 2048 bytes", "connectionUri 长度不能超过 2048 字节")}, nil
	}
	ci, err := pgclient.ParseURI(body.ConnectionUri)
	if err != nil {
		// Deliberately FIXED-TEXT: url.Error and friends embed the full URI
		// with credentials — never echo parse failures back (round-1 P1-02).
		return api.CreateDatabase400JSONResponse{Code: "invalid_request",
			Message: i18n.T(ctx, "connectionUri is not a valid, supported postgres:// URI (", "connectionUri 不是有效且受支持的 postgres:// URI（") + pgURIMsg(ctx, err) + i18n.T(ctx, ")", "）")}, nil
	}
	test, err := pgclient.Test(ctx, ci)
	if err != nil {
		// FIXED TEXT ONLY: connection errors can quote connection parameters
		// (host/db/user and even the password in libpq messages); echoing
		// them back leaks credentials no matter how thorough the redaction
		// (round-8 review — the last unfiltered API exit for the secret).
		// The full classified error goes to the server log, redacted.
		// ONE redacted error field only — the raw err field leaked the
		// credential in combination-escaped forms (round-9 review R9-P1-01).
		// Order matters (phase-8 review P1-01): whole-secret removal FIRST,
		// syntax-aware scrubbing second — the reverse order truncated the
		// secret and broke the whole-secret matcher downstream.
		a.srv.log.Error("connection test failed", "name", name,
			"keyword_view", ci.KeywordView(),
			"err", pgclient.SanitizeMessage(redact.Secrets([]string{ci.Password}, err.Error())))
		return api.CreateDatabase422JSONResponse{Code: "connection_test_failed",
			Message: i18n.T(ctx, "connection test failed — verify host, port, credentials and TLS mode", "连接测试失败——请检查主机、端口、凭据和 TLS 模式")}, nil
	}

	enc, err := crypto.Encrypt(a.srv.key, []byte(body.ConnectionUri))
	if err != nil {
		a.srv.log.Error("encrypt credentials", "err", err)
		return api.CreateDatabase500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}

	var id int64
	err = a.srv.store.DB.QueryRowContext(ctx,
		`INSERT INTO databases (name, platform, env_tag, conn_encrypted, server_version, sslmode, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, strftime('%s','now'), strftime('%s','now'))
		 RETURNING id`,
		name, platform, envTag, enc, test.ServerVersion, ci.SSLMode).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return api.CreateDatabase409JSONResponse{Code: "name_exists", Message: i18n.T(ctx, "a database with this name already exists", "同名数据库已存在")}, nil
		}
		a.srv.log.Error("create database", "err", err)
		return api.CreateDatabase500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	a.srv.log.Info("database registered", "id", id, "name", name,
		"host", ci.Host, "dbname", ci.DBName, "sslmode", ci.SSLMode, "server", test.ServerVersion)

	d, err := jobs.GetDatabase(a.srv.store.DB, id)
	if err != nil {
		a.srv.log.Error("get database after create", "id", id, "err", err)
		return api.CreateDatabase500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	// Surface the pooled-endpoint warning at registration time (P2-01): check
	// all endpoints in a multi-host URI so a pooled secondary is never missed.
	lang := i18n.FromContext(ctx)
	out := a.dbToAPI(d, lang)
	for _, ep := range ci.AllHosts() {
		if hint := platformpkg.PoolingHint(ep.Host, ep.Port); !hint.Empty() {
			text := hint.T(lang)
			out.PoolingWarning = &text
			a.srv.log.Warn("pooled endpoint registered", "id", id, "host", ep.Host, "hint", hint.En)
			break
		}
	}
	return api.CreateDatabase201JSONResponse(out), nil
}

func (a *apiService) GetDatabase(ctx context.Context, request api.GetDatabaseRequestObject) (api.GetDatabaseResponseObject, error) {
	d, err := jobs.GetDatabase(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.GetDatabase404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "database not found", "数据库不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get database", "err", err)
		return api.GetDatabase500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetDatabase200JSONResponse(a.dbToAPI(d, i18n.FromContext(ctx))), nil
}

func (a *apiService) DeleteDatabase(ctx context.Context, request api.DeleteDatabaseRequestObject) (api.DeleteDatabaseResponseObject, error) {
	// Soft delete in ONE atomic statement: the NOT EXISTS guard closes the
	// check-then-delete TOCTOU with Enqueue (round-1 review P1-06), and the
	// registration row (plus job history) survives for audit.
	res, err := a.srv.store.DB.ExecContext(ctx, `
		UPDATE databases SET
		  name = name || ' (deleted #' || id || '-' || lower(hex(randomblob(6))) || ')',
		  deleted_at = strftime('%s','now'), updated_at = strftime('%s','now')
		WHERE id = ? AND deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM jobs
		                  WHERE database_id = databases.id AND status IN ('pending','running'))`,
		request.Id)
	if err != nil {
		a.srv.log.Error("delete database", "id", request.Id, "err", err)
		return api.DeleteDatabase500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Distinguish "unknown" from "active job" for a precise status code.
		var n int
		if err := a.srv.store.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM databases WHERE id = ? AND deleted_at IS NULL`, request.Id).Scan(&n); err == nil && n == 1 {
			return api.DeleteDatabase409JSONResponse{Code: "job_active",
				Message: i18n.T(ctx, "a job is pending or running for this database", "该数据库已有任务在排队或运行中")}, nil
		}
		return api.DeleteDatabase404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "database not found", "数据库不存在")}, nil
	}
	return api.DeleteDatabase204Response{}, nil
}

// ---- backups / tasks ----

func (a *apiService) TriggerBackup(ctx context.Context, request api.TriggerBackupRequestObject) (api.TriggerBackupResponseObject, error) {
	if _, err := jobs.GetDatabase(a.srv.store.DB, request.Id); errors.Is(err, jobs.ErrNotFound) {
		return api.TriggerBackup404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "database not found", "数据库不存在")}, nil
	}
	jobID, err := a.srv.runner.Enqueue(ctx, request.Id)
	if errors.Is(err, jobs.ErrAlreadyQueued) {
		return api.TriggerBackup409JSONResponse{Code: "already_queued",
			Message: i18n.T(ctx, "a job is already pending or running for this database", "该数据库已有任务在排队或运行中")}, nil
	}
	if err != nil {
		a.srv.log.Error("enqueue", "err", err)
		return api.TriggerBackup500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	t, err := jobs.GetTask(a.srv.store.DB, jobID)
	if err != nil {
		a.srv.log.Error("get task after enqueue", "job", jobID, "err", err)
		return api.TriggerBackup500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.TriggerBackup202JSONResponse(taskToAPI(t, i18n.FromContext(ctx))), nil
}

func (a *apiService) ListTasks(ctx context.Context, _ api.ListTasksRequestObject) (api.ListTasksResponseObject, error) {
	tasks, err := jobs.ListTasks(a.srv.store.DB, 0, 50)
	if err != nil {
		a.srv.log.Error("list tasks", "err", err)
		return api.ListTasks500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	out := make([]api.Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, taskToAPI(t, i18n.FromContext(ctx)))
	}
	return api.ListTasks200JSONResponse{Tasks: out}, nil
}

func (a *apiService) GetTask(ctx context.Context, request api.GetTaskRequestObject) (api.GetTaskResponseObject, error) {
	t, err := jobs.GetTask(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.GetTask404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "task not found", "任务不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get task", "job", request.Id, "err", err)
		return api.GetTask500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetTask200JSONResponse(taskToAPI(t, i18n.FromContext(ctx))), nil
}

func (a *apiService) GetTaskVerifyReport(ctx context.Context, request api.GetTaskVerifyReportRequestObject) (api.GetTaskVerifyReportResponseObject, error) {
	rep, err := jobs.GetTaskVerifyReport(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.GetTaskVerifyReport404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "verification report not found", "未找到该任务的深度验证报告")}, nil
	}
	if err != nil {
		a.srv.log.Error("get task verify report", "job", request.Id, "err", err)
		return api.GetTaskVerifyReport500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetTaskVerifyReport200JSONResponse(verifyReportToAPI(rep)), nil
}

func (a *apiService) GetDatabaseVerifyChecks(ctx context.Context, request api.GetDatabaseVerifyChecksRequestObject) (api.GetDatabaseVerifyChecksResponseObject, error) {
	checks, err := jobs.GetDatabaseVerifyChecks(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.GetDatabaseVerifyChecks404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "database not found", "数据库不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get database verify checks", "id", request.Id, "err", err)
		return api.GetDatabaseVerifyChecks500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetDatabaseVerifyChecks200JSONResponse{Checks: sqlChecksToAPI(checks)}, nil
}

func (a *apiService) PutDatabaseVerifyChecks(ctx context.Context, request api.PutDatabaseVerifyChecksRequestObject) (api.PutDatabaseVerifyChecksResponseObject, error) {
	if request.Body == nil {
		return api.PutDatabaseVerifyChecks400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "request body is required", "请求体不能为空")}, nil
	}
	in := make([]verifier.SQLCheck, 0, len(request.Body.Checks))
	for _, c := range request.Body.Checks {
		in = append(in, verifier.SQLCheck{
			Name:   c.Name,
			SQL:    c.Sql,
			Expect: string(c.Expect),
		})
	}
	clean, err := verifier.NormalizeAndValidateSQLChecks(in)
	if err != nil {
		return api.PutDatabaseVerifyChecks400JSONResponse{Code: "invalid_verify_checks", Message: err.Error()}, nil
	}
	saved, err := jobs.SetDatabaseVerifyChecks(a.srv.store.DB, request.Id, clean)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.PutDatabaseVerifyChecks404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "database not found", "数据库不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("set database verify checks", "id", request.Id, "err", err)
		return api.PutDatabaseVerifyChecks500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.PutDatabaseVerifyChecks200JSONResponse{Checks: sqlChecksToAPI(saved)}, nil
}

func sqlChecksToAPI(in []verifier.SQLCheck) []api.VerifySQLCheck {
	out := make([]api.VerifySQLCheck, 0, len(in))
	for _, c := range in {
		out = append(out, api.VerifySQLCheck{
			Name:   c.Name,
			Sql:    c.SQL,
			Expect: api.VerifySQLCheckExpect(c.Expect),
		})
	}
	return out
}

func verifyReportToAPI(r *verifier.VerifyReport) api.VerifyReport {
	out := api.VerifyReport{
		Version:         r.Version,
		TocParsed:       r.TOCParsed,
		TableCountBasis: r.TableCountBasis,
		Objects: api.VerifyObjectSummary{
			TablesExpected:        r.Objects.TablesExpected,
			TablesRestored:        r.Objects.TablesRestored,
			PartitionedTables:     r.Objects.PartitionedTables,
			ViewsExpected:         r.Objects.ViewsExpected,
			ViewsRestored:         r.Objects.ViewsRestored,
			MatviewsExpected:      r.Objects.MatViewsExpected,
			MatviewsRestored:      r.Objects.MatViewsRestored,
			SequencesExpected:     r.Objects.SequencesExpected,
			SequencesRestored:     r.Objects.SequencesRestored,
			ForeignTablesExpected: r.Objects.ForeignTablesExpected,
			ForeignTablesRestored: r.Objects.ForeignTablesRestored,
			IndexesExpected:       r.Objects.IndexesExpected,
			IndexesRestored:       r.Objects.IndexesRestored,
			InvalidIndexes:        r.Objects.InvalidIndexes,
			TriggersExpected:      r.Objects.TriggersExpected,
			TriggersRestored:      r.Objects.TriggersRestored,
			RoutinesExpected:      r.Objects.RoutinesExpected,
			RoutinesRestored:      r.Objects.RoutinesRestored,
			ExtensionsExpected:    r.Objects.ExtensionsExpected,
			ExtensionsRestored:    r.Objects.ExtensionsRestored,
			LargeObjectsExpected:  r.Objects.LargeObjectsExpected,
			LargeObjectsRestored:  r.Objects.LargeObjectsRestored,
		},
		Rows: api.VerifyRowSummary{
			TotalRestored:      r.Rows.TotalRestored,
			ExactCountedTables: r.Rows.ExactCountedTables,
			StatCountedTables:  r.Rows.StatCountedTables,
		},
	}
	if r.SkippedTOCEntries > 0 {
		s := r.SkippedTOCEntries
		out.SkippedTocEntries = &s
	}
	if len(r.Rows.EmptyViolations) > 0 {
		v := append([]string(nil), r.Rows.EmptyViolations...)
		out.Rows.EmptyViolations = &v
	}
	if len(r.MissingObjects) > 0 {
		v := append([]string(nil), r.MissingObjects...)
		out.MissingObjects = &v
	}
	if len(r.InvalidIndexes) > 0 {
		v := append([]string(nil), r.InvalidIndexes...)
		out.InvalidIndexes = &v
	}
	if len(r.Tables) > 0 {
		tbls := make([]api.VerifyTableRowCheck, 0, len(r.Tables))
		for _, t := range r.Tables {
			item := api.VerifyTableRowCheck{
				Schema:       t.Schema,
				Name:         t.Name,
				RestoredRows: t.RestoredRows,
				CountMode:    api.VerifyTableRowCheckCountMode(t.CountMode),
				Status:       api.VerifyTableRowCheckStatus(t.Status),
			}
			if t.SourceEstRows != nil {
				v := *t.SourceEstRows
				item.SourceEstRows = &v
			}
			tbls = append(tbls, item)
		}
		out.Tables = &tbls
	}
	if r.TablesTruncated {
		tr := true
		out.TablesTruncated = &tr
	}
	if len(r.SQLChecks) > 0 {
		sc := make([]api.VerifySQLCheckResult, 0, len(r.SQLChecks))
		for _, c := range r.SQLChecks {
			item := api.VerifySQLCheckResult{
				Name:       c.Name,
				Expect:     api.VerifySQLCheckResultExpect(c.Expect),
				Passed:     c.Passed,
				DurationMs: c.DurationMs,
				Detail:     c.Detail,
			}
			if c.Error != "" {
				e := c.Error
				item.Error = &e
			}
			sc = append(sc, item)
		}
		out.SqlChecks = &sc
	}
	if len(r.Warnings) > 0 {
		w := append([]string(nil), r.Warnings...)
		out.Warnings = &w
	}
	if r.VerifierMode != "" {
		vm := api.VerifyReportVerifierMode(r.VerifierMode)
		out.VerifierMode = &vm
	}
	if len(r.PreloadedLibraries) > 0 {
		pl := append([]string(nil), r.PreloadedLibraries...)
		out.PreloadedLibraries = &pl
	}
	if r.TimescaleDBHooks {
		th := true
		out.TimescaledbHooks = &th
	}
	if len(r.ChecksSkipped) > 0 {
		cs := append([]string(nil), r.ChecksSkipped...)
		out.ChecksSkipped = &cs
	}
	if len(r.ExcludedDataTables) > 0 {
		ed := append([]string(nil), r.ExcludedDataTables...)
		out.ExcludedDataTables = &ed
	}
	return out
}

func (a *apiService) CancelTask(ctx context.Context, request api.CancelTaskRequestObject) (api.CancelTaskResponseObject, error) {
	if _, err := jobs.GetTask(a.srv.store.DB, request.Id); errors.Is(err, jobs.ErrNotFound) {
		// The contract declares 202/409/500; unknown ids are not cancelable.
		return api.CancelTask409JSONResponse{Code: "not_found", Message: i18n.T(ctx, "task not found", "任务不存在")}, nil
	} else if err != nil {
		a.srv.log.Error("get task for cancel", "job", request.Id, "err", err)
		return api.CancelTask500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if err := a.srv.runner.Cancel(request.Id); err != nil {
		return api.CancelTask409JSONResponse{Code: "not_cancelable",
			Message: i18n.T(ctx, "task is not pending or running", "任务不在排队或运行状态，无法取消")}, nil
	}
	nt, err := jobs.GetTask(a.srv.store.DB, request.Id)
	if err != nil {
		a.srv.log.Error("get task after cancel", "job", request.Id, "err", err)
		return api.CancelTask500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.CancelTask202JSONResponse(taskToAPI(nt, i18n.FromContext(ctx))), nil
}

// ---- mapping helpers ----

func (a *apiService) dbToAPI(d *jobs.Database, lang i18n.Lang) api.Database {
	out := api.Database{
		Id:            d.ID,
		Name:          d.Name,
		Platform:      api.DatabasePlatform(d.Platform),
		EnvTag:        d.EnvTag,
		ServerVersion: d.ServerVersion,
		SslMode:       d.SSLMode,
		DestinationId: d.DestinationID,
		CreatedAt:     d.CreatedAt,
		UpdatedAt:     d.UpdatedAt,
	}
	if d.LastTask != nil {
		t := taskToAPI(d.LastTask, lang)
		out.LastTask = &t
	}
	return out
}

// ranVerification reports whether the job reached a verifier outcome, so a
// legitimate zero (tables) is not omitted from the response (round-2 P2-02:
// verified-with-zero-tables must serialize its 0).
func ranVerification(status string) bool {
	return status == "verified" || status == "failed" || status == "unsupported"
}

func taskToAPI(t *jobs.Task, lang i18n.Lang) api.Task {
	out := api.Task{
		Id:         t.ID,
		DatabaseId: t.DatabaseID,
		Status:     api.TaskStatus(t.Status),
		Attempt:    int(t.Attempt),
	}
	if t.ErrorClass != "" {
		ec := api.TaskErrorClass(t.ErrorClass)
		out.ErrorClass = &ec
		if t.Status == "failed" {
			rem := jobs.RemediationMsg(t.ErrorClass).T(lang)
			out.Remediation = &rem
		}
	}
	if t.ErrorMessage != "" {
		out.ErrorMessage = &t.ErrorMessage
	}
	if t.ArtifactSHA256 != "" {
		out.ArtifactSha256 = &t.ArtifactSHA256
	}
	if t.ArtifactSize > 0 {
		out.ArtifactSize = &t.ArtifactSize
	}
	hm := t.HasManifest
	out.HasManifest = &hm
	cr := t.CancelRequested
	out.CancelRequested = &cr
	out.ScheduledAt = &t.ScheduledAt
	if t.StartedAt != nil {
		out.StartedAt = t.StartedAt
	}
	if t.FinishedAt != nil {
		out.FinishedAt = t.FinishedAt
	}
	// Phase 5/6: verification state machine and kit availability — the API
	// reads the authoritative jobs row, never the stats snapshot (P2-02).
	if t.Platform != "" {
		p := api.TaskPlatform(t.Platform)
		out.Platform = &p
	}
	if t.VerifyStatus != "" {
		vs := api.TaskVerifyStatus(t.VerifyStatus)
		out.VerifyStatus = &vs
	}
	if t.VerifyDetail != "" {
		vd := t.VerifyDetail
		out.VerifyDetail = &vd
	}
	if t.VerifyTables > 0 || ranVerification(t.VerifyStatus) {
		vt := t.VerifyTables
		out.VerifyTables = &vt
	}
	if t.VerifyRows > 0 || (ranVerification(t.VerifyStatus) && t.HasVerifyReport) {
		vr := t.VerifyRows
		out.VerifyRows = &vr
	}
	if t.VerifyDurationSecs > 0 {
		vdur := t.VerifyDurationSecs
		out.VerifyDurationSecs = &vdur
	}
	if t.VerifyProfile != "" {
		vp := t.VerifyProfile
		out.VerifyProfile = &vp
	}
	hvr := t.HasVerifyReport
	out.HasVerifyReport = &hvr
	hrk := t.HasRecoveryKit
	out.HasRecoveryKit = &hrk
	if t.ArchiveFormat != "" {
		af := api.TaskArchiveFormat(t.ArchiveFormat)
		out.ArchiveFormat = &af
	}
	if t.DumpJobs > 0 {
		dj := t.DumpJobs
		out.DumpJobs = &dj
	}
	hg := t.HasGlobals
	out.HasGlobals = &hg
	if t.RemoteState != "" {
		rs := api.TaskRemoteState(t.RemoteState)
		out.RemoteState = &rs
	}
	return out
}

func envTagOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
