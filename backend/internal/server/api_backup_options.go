package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/web-casa/supacove/backend/internal/api"
	"github.com/web-casa/supacove/backend/internal/i18n"
	"github.com/web-casa/supacove/backend/internal/jobs"
	"github.com/web-casa/supacove/backend/internal/storage"
)

func backupOptionsToAPI(o jobs.BackupOptions) api.DatabaseBackupOptions {
	inc := o.IncludeSchemas
	if inc == nil {
		inc = []string{}
	}
	exc := o.ExcludeSchemas
	if exc == nil {
		exc = []string{}
	}
	excData := o.ExcludeTableData
	if excData == nil {
		excData = []string{}
	}
	return api.DatabaseBackupOptions{
		IncludeSchemas:   inc,
		ExcludeSchemas:   exc,
		ExcludeTableData: excData,
		IncludeGlobals:   o.IncludeGlobals,
		DumpJobs:         o.DumpJobs,
		RestoreJobs:      o.RestoreJobs,
	}
}

func (a *apiService) GetDatabaseBackupOptions(ctx context.Context, request api.GetDatabaseBackupOptionsRequestObject) (api.GetDatabaseBackupOptionsResponseObject, error) {
	opts, err := jobs.GetDatabaseBackupOptions(a.srv.store.DB, request.Id)
	if errors.Is(err, sql.ErrNoRows) {
		return api.GetDatabaseBackupOptions404JSONResponse{
			Code:    "not_found",
			Message: i18n.T(ctx, "database not found", "数据库不存在"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("get database backup options", "id", request.Id, "err", err)
		return api.GetDatabaseBackupOptions500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetDatabaseBackupOptions200JSONResponse(backupOptionsToAPI(opts)), nil
}

func (a *apiService) PutDatabaseBackupOptions(ctx context.Context, request api.PutDatabaseBackupOptionsRequestObject) (api.PutDatabaseBackupOptionsResponseObject, error) {
	if request.Body == nil {
		return api.PutDatabaseBackupOptions400JSONResponse{
			Code:    "invalid_request",
			Message: i18n.T(ctx, "request body required", "请求体不能为空"),
		}, nil
	}
	in := jobs.BackupOptions{
		IncludeSchemas:   request.Body.IncludeSchemas,
		ExcludeSchemas:   request.Body.ExcludeSchemas,
		ExcludeTableData: request.Body.ExcludeTableData,
		IncludeGlobals:   request.Body.IncludeGlobals,
		DumpJobs:         request.Body.DumpJobs,
		RestoreJobs:      request.Body.RestoreJobs,
	}
	if err := in.Validate(); err != nil {
		return api.PutDatabaseBackupOptions400JSONResponse{
			Code:    "invalid_backup_options",
			Message: err.Error(),
		}, nil
	}
	saved, err := jobs.SetDatabaseBackupOptions(a.srv.store.DB, request.Id, in)
	if errors.Is(err, sql.ErrNoRows) {
		return api.PutDatabaseBackupOptions404JSONResponse{
			Code:    "not_found",
			Message: i18n.T(ctx, "database not found", "数据库不存在"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("put database backup options", "id", request.Id, "err", err)
		return api.PutDatabaseBackupOptions500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	a.srv.log.Info("database backup options updated",
		"database_id", request.Id,
		"include_schemas", len(saved.IncludeSchemas),
		"exclude_schemas", len(saved.ExcludeSchemas),
		"exclude_table_data", len(saved.ExcludeTableData),
		"include_globals", saved.IncludeGlobals,
		"dump_jobs", saved.DumpJobs,
		"restore_jobs", saved.RestoreJobs,
	)
	return api.PutDatabaseBackupOptions200JSONResponse(backupOptionsToAPI(saved)), nil
}

// DownloadTaskGlobals streams the optional companion pg_dumpall --globals-only
// encrypted file from local staging or remote storage (O(1) memory proxy).
func (a *apiService) DownloadTaskGlobals(ctx context.Context, request api.DownloadTaskGlobalsRequestObject) (api.DownloadTaskGlobalsResponseObject, error) {
	t, err := jobs.GetTask(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.DownloadTaskGlobals404JSONResponse{
			Code:    "not_found",
			Message: i18n.T(ctx, "task not found", "任务不存在"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("get task for globals download", "job", request.Id, "err", err)
		return api.DownloadTaskGlobals500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if t.Status != "succeeded" || !t.HasGlobals {
		return api.DownloadTaskGlobals404JSONResponse{
			Code:    "not_available",
			Message: i18n.T(ctx, "no companion globals artifact available for this task", "该任务没有可下载的全局对象工件"),
		}, nil
	}

	disp := fmt.Sprintf(`attachment; filename="backup-job%d.globals.sql.age"`, request.Id)

	// 1) Fast path: local staged globals ciphertext exists.
	if t.GlobalsPath != "" {
		if f, st, oerr := openUnderStaging(a.srv.stagingDir, t.GlobalsPath); oerr == nil {
			return api.DownloadTaskGlobals200ApplicationoctetStreamResponse{
				Body: f,
				Headers: api.DownloadTaskGlobals200ResponseHeaders{
					ContentDisposition: disp,
				},
				ContentLength: st.Size(),
			}, nil
		}
	}

	// 2) Remote streaming proxy fallback.
	if t.RemoteState != "committed" || t.DestinationID <= 0 || t.RemoteGlobalsKey == "" {
		return api.DownloadTaskGlobals404JSONResponse{
			Code:    "not_available",
			Message: i18n.T(ctx, "companion globals file no longer present", "全局对象文件已不存在"),
		}, nil
	}
	backend, err := a.srv.runner.BuildBackendByID(ctx, t.DestinationID)
	if errors.Is(err, jobs.ErrDestinationNotFound) {
		return api.DownloadTaskGlobals409JSONResponse{
			Code: "destination_removed",
			Message: i18n.T(ctx,
				"the destination this backup was uploaded to has been deleted; fetch the object from the remote store directly",
				"这份备份所在的目的地已被删除；请直接从远端存储获取该对象"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("remote globals download backend", "job", request.Id, "err", err)
		return api.DownloadTaskGlobals500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	dlCtx, dlCancel := context.WithTimeout(ctx, 15*time.Minute)
	rc, remoteSize, err := backend.Get(dlCtx, t.RemoteGlobalsKey)
	if err != nil {
		dlCancel()
		if storage.IsNotFound(err) {
			return api.DownloadTaskGlobals404JSONResponse{
				Code:    "not_available",
				Message: i18n.T(ctx, "remote globals object no longer present", "远端全局对象已不存在"),
			}, nil
		}
		a.srv.log.Error("remote globals proxy get failed", "job", request.Id, "err", err)
		return api.DownloadTaskGlobals500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if remoteSize >= 0 && t.GlobalsSize > 0 && remoteSize != t.GlobalsSize {
		_ = rc.Close()
		dlCancel()
		a.srv.log.Warn("remote globals object size mismatch", "job", request.Id, "remote_size", remoteSize, "expected_size", t.GlobalsSize)
		return api.DownloadTaskGlobals409JSONResponse{
			Code: "remote_object_mismatch",
			Message: i18n.T(ctx,
				"remote globals object size does not match the recorded size",
				"远端全局对象大小与备份记录不一致，已拒绝下载"),
		}, nil
	}
	contentLength := int64(0)
	if remoteSize > 0 {
		contentLength = remoteSize
	}
	return api.DownloadTaskGlobals200ApplicationoctetStreamResponse{
		Body: &cancelOnCloseReader{ReadCloser: rc, cancel: dlCancel},
		Headers: api.DownloadTaskGlobals200ResponseHeaders{
			ContentDisposition: disp,
		},
		ContentLength: contentLength,
	}, nil
}
