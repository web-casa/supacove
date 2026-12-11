package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/web-casa/supacove/backend/internal/api"
	"github.com/web-casa/supacove/backend/internal/i18n"
	"github.com/web-casa/supacove/backend/internal/jobs"
	"github.com/web-casa/supacove/backend/internal/redact"
	"github.com/web-casa/supacove/backend/internal/storage"
)

// Phase 3 API surface: destinations (BYOS), reconciliation and downloads.
// All authenticated by the default-deny guard.

// fullDestToAPI maps a decrypted destination to its API-safe view.
func fullDestToAPI(d *jobs.Destination) api.Destination {
	v := d.View()
	return destViewToAPI(v)
}

func destViewToAPI(d *jobs.DestinationView) api.Destination {
	endpoint := d.Endpoint
	region := d.Region
	prefix := d.Prefix
	authMode := d.AuthMode
	hostKey := d.HostKey
	skipHK := d.InsecureSkipHostKey
	return api.Destination{
		Id:                  d.ID,
		Name:                d.Name,
		Platform:            api.DestinationPlatform(d.Platform),
		Endpoint:            &endpoint,
		Region:              &region,
		Bucket:              d.Bucket,
		Prefix:              &prefix,
		AuthMode:            &authMode,
		HostKey:             &hostKey,
		InsecureSkipHostKey: &skipHK,
		VerifyReadback:      &d.VerifyReadback,
		KeepRemote:          d.KeepRemote,
		KeepDays:            d.KeepDays,
		CreatedAt:           d.CreatedAt,
		UpdatedAt:           d.UpdatedAt,
	}
}

func (a *apiService) ListDestinations(ctx context.Context, _ api.ListDestinationsRequestObject) (api.ListDestinationsResponseObject, error) {
	dests, err := a.srv.runner.ListDestinations(ctx)
	if err != nil {
		a.srv.log.Error("list destinations", "err", err)
		return api.ListDestinations500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	out := make([]api.Destination, 0, len(dests))
	for _, d := range dests {
		out = append(out, destViewToAPI(d))
	}
	return api.ListDestinations200JSONResponse{Destinations: out}, nil
}

func (a *apiService) CreateDestination(ctx context.Context, request api.CreateDestinationRequestObject) (api.CreateDestinationResponseObject, error) {
	body := request.Body
	if body == nil {
		return api.CreateDestination400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "request body required", "缺少请求体")}, nil
	}
	platform := "s3"
	if body.Platform != nil {
		platform = string(*body.Platform)
	}
	if body.KeepRemote != nil && *body.KeepRemote < 1 {
		return api.CreateDestination400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "keepRemote must be at least 1", "keepRemote 至少为 1")}, nil
	}
	if body.KeepDays != nil && *body.KeepDays < 0 {
		return api.CreateDestination400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "keepDays must be non-negative", "keepDays 不能为负数")}, nil
	}
	authMode := ""
	if body.AuthMode != nil {
		authMode = string(*body.AuthMode)
	}
	in := jobs.Destination{
		Name:                body.Name,
		Platform:            platform,
		Endpoint:            derefString(body.Endpoint),
		Region:              derefString(body.Region),
		Bucket:              body.Bucket,
		Prefix:              derefString(body.Prefix),
		AccessKey:           body.AccessKey,
		SecretKey:           body.SecretKey,
		AuthMode:            authMode,
		HostKey:             derefString(body.HostKey),
		Passphrase:          derefString(body.Passphrase),
		InsecureSkipHostKey: body.InsecureSkipHostKey != nil && *body.InsecureSkipHostKey,
		// The contract's default is true: an omitted field must not store false.
		VerifyReadback: body.VerifyReadback == nil || *body.VerifyReadback,
		KeepRemote:     derefInt(body.KeepRemote, 10),
		KeepDays:       derefInt(body.KeepDays, 0),
	}

	id, err := a.srv.runner.CreateDestination(ctx, in, true)
	switch {
	case err == nil:
	case errors.Is(err, jobs.ErrDestinationNameExists):
		return api.CreateDestination409JSONResponse{Code: "name_exists", Message: i18n.T(ctx, "a destination with this name already exists", "同名目的地已存在")}, nil
	default:
		// Live-test or validation failure. App-owned validation texts are
		// localized first (they never contain secrets); everything else —
		// provider diagnostics that may echo the endpoint — is secret
		// -redacted before returning.
		msg := destinationMsg(ctx, err, in.Secrets())
		if errors.Is(err, storage.ErrDiagnosticFailed) {
			return api.CreateDestination422JSONResponse{Code: "diagnostic_test_failed",
				Message: msg}, nil
		}
		return api.CreateDestination400JSONResponse{Code: "invalid_request", Message: msg}, nil
	}

	dest, err := a.srv.runner.GetDestination(ctx, id)
	if err != nil {
		a.srv.log.Error("get destination after create", "id", id, "err", err)
		return api.CreateDestination500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	a.srv.log.Info("destination created", "id", id, "name", dest.Name,
		"platform", dest.Platform, "bucket", dest.Bucket)
	return api.CreateDestination201JSONResponse(fullDestToAPI(dest)), nil
}

// ProbeSFTPHostKey probes an SFTP server's SSH public key and SHA-256
// fingerprint without authenticating, guarded by netguard and a dedicated
// sliding-window rate limiter.
func (a *apiService) ProbeSFTPHostKey(ctx context.Context, request api.ProbeSFTPHostKeyRequestObject) (api.ProbeSFTPHostKeyResponseObject, error) {
	if request.Body == nil || strings.TrimSpace(request.Body.Endpoint) == "" {
		return api.ProbeSFTPHostKey400JSONResponse{
			Code:    "invalid_request",
			Message: i18n.T(ctx, "SFTP endpoint is required (host[:port])", "请填写 SFTP 主机地址（host[:port]）"),
		}, nil
	}
	if !a.srv.allowSFTPProbe() {
		return api.ProbeSFTPHostKey429JSONResponse{
			Code:    "rate_limited",
			Message: i18n.T(ctx, "too many SFTP probe requests; try again later", "SFTP 指纹探测过于频繁，请稍后再试"),
		}, nil
	}
	norm, err := storage.NormalizeSFTPEndpoint(request.Body.Endpoint)
	if err != nil {
		return api.ProbeSFTPHostKey400JSONResponse{
			Code:    "invalid_request",
			Message: destinationMsg(ctx, err, nil),
		}, nil
	}
	res, err := storage.ProbeSFTPHostKey(ctx, norm)
	if err != nil {
		a.srv.log.Warn("sftp host key probe failed", "endpoint", norm, "err", err)
		return api.ProbeSFTPHostKey422JSONResponse{
			Code: "probe_failed",
			Message: i18n.T(ctx,
				"could not probe SFTP host key; check host, port, firewall, and SSH server availability",
				"无法探测 SFTP 主机指纹；请检查主机地址、端口、防火墙与 SSH 服务状态"),
		}, nil
	}
	a.srv.log.Info("sftp host key probed", "endpoint", res.Endpoint, "key_type", res.KeyType, "fingerprint", res.Fingerprint)
	return api.ProbeSFTPHostKey200JSONResponse{
		Endpoint:    res.Endpoint,
		Fingerprint: res.Fingerprint,
		KeyType:     res.KeyType,
		PublicKey:   res.PublicKey,
	}, nil
}

func (a *apiService) DeleteDestination(ctx context.Context, request api.DeleteDestinationRequestObject) (api.DeleteDestinationResponseObject, error) {
	err := a.srv.runner.DeleteDestination(ctx, request.Id)
	switch {
	case err == nil:
		return api.DeleteDestination204Response{}, nil
	case errors.Is(err, jobs.ErrDestinationNotFound):
		return api.DeleteDestination404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "destination not found", "目的地不存在")}, nil
	case errors.Is(err, jobs.ErrDestinationInUse):
		return api.DeleteDestination409JSONResponse{Code: "in_use", Message: i18n.T(ctx,
			"a database still uses this destination; assign it another one or none first",
			"仍有数据库在使用这个目的地；请先为它改绑或解绑")}, nil
	default:
		return api.DeleteDestination409JSONResponse{Code: "upload_in_flight", Message: uploadInFlightMsg(ctx, err)}, nil
	}
}

func (a *apiService) TestDestination(ctx context.Context, request api.TestDestinationRequestObject) (api.TestDestinationResponseObject, error) {
	dest, err := a.srv.runner.GetDestination(ctx, request.Id)
	if errors.Is(err, jobs.ErrDestinationNotFound) {
		return api.TestDestination404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "destination not found", "目的地不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get destination for test", "id", request.Id, "err", err)
		return api.TestDestination500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	diag, ok := a.srv.runner.DiagnosticTester(ctx, dest)
	if !ok {
		a.srv.log.Error("destination diagnostic tester unavailable", "id", request.Id)
		return api.TestDestination500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if err := diag.DiagnosticTest(ctx); err != nil {
		return api.TestDestination422JSONResponse{Code: "diagnostic_test_failed",
			Message: redact.Secrets(dest.Secrets(), err.Error())}, nil
	}
	return api.TestDestination200JSONResponse{Status: api.Ok}, nil
}

func (a *apiService) ReconcileDestination(ctx context.Context, request api.ReconcileDestinationRequestObject) (api.ReconcileDestinationResponseObject, error) {
	report, err := a.srv.runner.Reconcile(ctx, request.Id)
	if errors.Is(err, jobs.ErrDestinationNotFound) {
		return api.ReconcileDestination404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "destination not found", "目的地不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("reconcile", "err", err)
		return api.ReconcileDestination500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.ReconcileDestination200JSONResponse{
		DestinationId: report.DestinationID,
		GeneratedAt:   report.GeneratedAt.Unix(),
		RemoteObjects: report.RemoteObjects,
		Matched:       report.Matched,
		Orphaned:      &report.Orphaned,
		Missing:       &report.Missing,
		Uncommitted:   &report.Uncommitted,
	}, nil
}

func (a *apiService) AssignDatabaseDestination(ctx context.Context, request api.AssignDatabaseDestinationRequestObject) (api.AssignDatabaseDestinationResponseObject, error) {
	body := request.Body
	var destID int64
	if body != nil && body.DestinationId != nil {
		destID = *body.DestinationId
	}
	if err := a.srv.runner.AssignDestination(ctx, request.Id, destID); err != nil {
		if strings.Contains(err.Error(), "not found or a job is active") {
			return api.AssignDatabaseDestination409JSONResponse{Code: "not_assignable", Message: assignMsg(ctx, err)}, nil
		}
		if errors.Is(err, jobs.ErrDestinationNotFound) {
			return api.AssignDatabaseDestination409JSONResponse{Code: "not_assignable", Message: i18n.T(ctx, "destination not found", "目的地不存在")}, nil
		}
		a.srv.log.Error("assign destination", "err", err)
		return api.AssignDatabaseDestination500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.AssignDatabaseDestination200JSONResponse{Status: api.Ok}, nil
}

// openUnderStaging opens path for reading, refusing to escape the staging
// directory — including through symlinks (round-2 R2-P2-01: lexical
// Abs+prefix containment does not resolve symlinks; os.OpenRoot uses
// directory-relative opens that cannot traverse out of the root). The path
// must be the staging-internal absolute path recorded in the DB.
func openUnderStaging(stagingDir, path string) (*os.File, os.FileInfo, error) {
	stagingAbs, err := filepath.Abs(stagingDir)
	if err != nil {
		return nil, nil, err
	}
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	rel, err := filepath.Rel(stagingAbs, pathAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, nil, errors.New("path resolves outside the staging directory")
	}
	root, err := os.OpenRoot(stagingAbs)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		f.Close()
		return nil, nil, errors.New("not a regular file")
	}
	return f, st, nil
}

// GetTaskDownloadURL returns a short-lived presigned GET URL for a
// remotely-committed backup. The URL is a bearer secret: it is returned to
// the authenticated caller and never logged.
func (a *apiService) GetTaskDownloadURL(ctx context.Context, request api.GetTaskDownloadURLRequestObject) (api.GetTaskDownloadURLResponseObject, error) {
	t, err := jobs.GetTask(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.GetTaskDownloadURL404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "task not found", "任务不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get task for download url", "job", request.Id, "err", err)
		return api.GetTaskDownloadURL500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if t.Status != "succeeded" || t.RemoteState != "committed" || t.RemoteObjectKey == "" {
		return api.GetTaskDownloadURL409JSONResponse{Code: "not_remotely_committed",
			Message: i18n.T(ctx, "this backup is not committed to a remote destination", "这份备份尚未提交到远端目的地")}, nil
	}
	backend, err := a.srv.runner.BuildBackendByID(ctx, t.DestinationID)
	if errors.Is(err, jobs.ErrDestinationNotFound) {
		return api.GetTaskDownloadURL409JSONResponse{Code: "destination_removed",
			Message: i18n.T(ctx,
				"the destination this backup was uploaded to has been deleted; fetch the object from the bucket directly",
				"这份备份所在的目的地已被删除；请直接从存储桶获取该对象")}, nil
	}
	if err != nil {
		a.srv.log.Error("download backend", "err", err)
		return api.GetTaskDownloadURL500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	const ttl = 15 * time.Minute
	url, err := backend.Presign(ctx, t.RemoteObjectKey, ttl)
	if errors.Is(err, storage.ErrPresignUnsupported) {
		return api.GetTaskDownloadURL409JSONResponse{
			Code: "presign_unsupported",
			Message: i18n.T(ctx,
				"this storage platform does not support presigned URLs; download via /api/tasks/{id}/download instead",
				"该存储平台不支持预签名下载链接，请改用 /api/tasks/{id}/download 流式下载"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("presign failed", "err", err)
		return api.GetTaskDownloadURL500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetTaskDownloadURL200JSONResponse{
		Url:       url,
		ExpiresAt: time.Now().Add(ttl).Unix(),
	}, nil
}

// DownloadTask streams a backup ciphertext from local staging when present,
// falling back to an O(1)-memory streaming proxy from remote storage (SFTP,
// WebDAV, or S3) when the local copy has been pruned and the task is remotely
// committed.
func (a *apiService) DownloadTask(ctx context.Context, request api.DownloadTaskRequestObject) (api.DownloadTaskResponseObject, error) {
	t, err := jobs.GetTask(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.DownloadTask404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "task not found", "任务不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get task for download", "job", request.Id, "err", err)
		return api.DownloadTask500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if t.Status != "succeeded" {
		return api.DownloadTask404JSONResponse{Code: "not_available", Message: i18n.T(ctx, "no artifact available for this task", "该任务没有可下载工件")}, nil
	}

	artifactExt := ".dump.age"
	if t.ArchiveFormat == "directory_tar" || strings.HasSuffix(t.RemoteObjectKey, ".dir.tar.age") {
		artifactExt = ".dir.tar.age"
	}

	// 1) Fast path: local staged ciphertext exists.
	artifactPath, err := a.srv.runner.TaskArtifactPath(ctx, request.Id)
	if err != nil {
		a.srv.log.Error("task artifact path", "job", request.Id, "err", err)
		return api.DownloadTask500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if artifactPath != "" {
		if strings.HasSuffix(artifactPath, ".dir.tar.age") {
			artifactExt = ".dir.tar.age"
		}
		if f, st, oerr := openUnderStaging(a.srv.stagingDir, artifactPath); oerr == nil {
			return api.DownloadTask200ApplicationoctetStreamResponse{
				Body: f,
				Headers: api.DownloadTask200ResponseHeaders{
					ContentDisposition: fmt.Sprintf(`attachment; filename="backup-job%d%s"`, request.Id, artifactExt),
				},
				ContentLength: st.Size(),
			}, nil
		}
	}

	// 2) Remote streaming proxy fallback (essential for SFTP/WebDAV where
	// presigned URLs do not exist, and convenient for pruned local artifacts).
	if t.RemoteState != "committed" || t.DestinationID <= 0 || t.RemoteObjectKey == "" {
		return api.DownloadTask404JSONResponse{Code: "not_available",
			Message: i18n.T(ctx, "artifact file no longer present", "工件文件已不存在")}, nil
	}
	backend, err := a.srv.runner.BuildBackendByID(ctx, t.DestinationID)
	if errors.Is(err, jobs.ErrDestinationNotFound) {
		return api.DownloadTask409JSONResponse{
			Code: "destination_removed",
			Message: i18n.T(ctx,
				"the destination this backup was uploaded to has been deleted; fetch the object from the remote store directly",
				"这份备份所在的目的地已被删除；请直接从远端存储获取该对象"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("remote download backend", "job", request.Id, "err", err)
		return api.DownloadTask500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	// Bound remote proxy transfers so a stalled client cannot hold an SFTP or
	// WebDAV read slot indefinitely (cancel fires when Close() runs or the
	// hard cap expires).
	dlCtx, dlCancel := context.WithTimeout(ctx, 30*time.Minute)
	rc, remoteSize, err := backend.Get(dlCtx, t.RemoteObjectKey)
	if err != nil {
		dlCancel()
		if storage.IsNotFound(err) {
			return api.DownloadTask404JSONResponse{Code: "not_available",
				Message: i18n.T(ctx, "remote backup object no longer present", "远端备份对象已不存在")}, nil
		}
		a.srv.log.Error("remote proxy get failed", "job", request.Id, "err", err)
		return api.DownloadTask500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if remoteSize >= 0 && t.ArtifactSize > 0 && remoteSize != t.ArtifactSize {
		_ = rc.Close()
		dlCancel()
		a.srv.log.Warn("remote proxy object size mismatch", "job", request.Id, "remote_size", remoteSize, "expected_size", t.ArtifactSize)
		return api.DownloadTask409JSONResponse{
			Code: "remote_object_mismatch",
			Message: i18n.T(ctx,
				"remote object size does not match the recorded backup size",
				"远端对象大小与备份记录不一致，已拒绝下载"),
		}, nil
	}
	// Only emit Content-Length when the remote backend reported a positive exact
	// size; when unknown (e.g. chunked WebDAV -1), pass 0 so net/http streams
	// chunked without risking a mismatched Content-Length header.
	contentLength := int64(0)
	if remoteSize > 0 {
		contentLength = remoteSize
	}
	return api.DownloadTask200ApplicationoctetStreamResponse{
		Body: &cancelOnCloseReader{ReadCloser: rc, cancel: dlCancel},
		Headers: api.DownloadTask200ResponseHeaders{
			ContentDisposition: fmt.Sprintf(`attachment; filename="backup-job%d%s"`, request.Id, artifactExt),
		},
		ContentLength: contentLength,
	}, nil
}

type cancelOnCloseReader struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReader) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}

// DownloadRecoveryKit streams the generated restore.sh recovery kit for a
// succeeded backup (phase-5 review P1-09: the kit is part of the delivered
// backup, not a leftover file). The path must resolve under the staging
// directory, same containment rule as the artifact download.
func (a *apiService) DownloadRecoveryKit(ctx context.Context, request api.DownloadRecoveryKitRequestObject) (api.DownloadRecoveryKitResponseObject, error) {
	t, err := jobs.GetTask(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.DownloadRecoveryKit404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "task not found", "任务不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get task for kit download", "job", request.Id, "err", err)
		return api.DownloadRecoveryKit500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	if t.Status != "succeeded" || !t.HasRecoveryKit {
		return api.DownloadRecoveryKit404JSONResponse{Code: "not_available",
			Message: i18n.T(ctx, "no recovery kit for this task", "该任务没有恢复套件")}, nil
	}
	f, st, err := openUnderStaging(a.srv.stagingDir, t.RecoveryKitPath)
	if err != nil {
		a.srv.log.Error("kit open failed (containment or absence)", "job", request.Id, "err", err)
		return api.DownloadRecoveryKit404JSONResponse{Code: "not_available",
			Message: i18n.T(ctx, "recovery kit file no longer present; it is regenerated at the next startup", "恢复套件文件已不存在；下次启动时会重新生成")}, nil
	}
	return api.DownloadRecoveryKit200TextxShellscriptResponse{
		Body: f,
		Headers: api.DownloadRecoveryKit200ResponseHeaders{
			ContentDisposition: fmt.Sprintf(`attachment; filename="restore-job%d.sh"`, request.Id),
		},
		ContentLength: st.Size(),
	}, nil
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func derefInt(v *int, def int) int {
	if v == nil {
		return def
	}
	return *v
}
