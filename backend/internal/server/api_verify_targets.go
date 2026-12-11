package server

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/web-casa/supacove/backend/internal/api"
	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/i18n"
	"github.com/web-casa/supacove/backend/internal/jobs"
	"github.com/web-casa/supacove/backend/internal/pgclient"
	"github.com/web-casa/supacove/backend/internal/verifier"
)

func verifyTargetToAPI(t *jobs.VerifyTarget) api.VerifyTarget {
	exts := t.AvailableExts
	if exts == nil {
		exts = []string{}
	}
	return api.VerifyTarget{
		Id:            t.ID,
		Name:          t.Name,
		Host:          t.Host,
		Port:          t.Port,
		Dbname:        t.DBName,
		SslMode:       t.SSLMode,
		ServerVersion: t.ServerVersion,
		ServerMajor:   t.ServerMajor,
		AvailableExts: exts,
		IsSuperuser:   t.IsSuperuser,
		AllowSameHost: t.AllowSameHost,
		DataAckAt:     t.DataAckAt,
		CreatedAt:     t.CreatedAt,
		UpdatedAt:     t.UpdatedAt,
	}
}

func (a *apiService) ListVerifyTargets(ctx context.Context, _ api.ListVerifyTargetsRequestObject) (api.ListVerifyTargetsResponseObject, error) {
	list, err := jobs.ListVerifyTargets(a.srv.store.DB, a.srv.key)
	if err != nil {
		a.srv.log.Error("list verify targets", "err", err)
		return api.ListVerifyTargets500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	out := make([]api.VerifyTarget, 0, len(list))
	for _, t := range list {
		out = append(out, verifyTargetToAPI(t))
	}
	return api.ListVerifyTargets200JSONResponse{Targets: out}, nil
}

func (a *apiService) CreateVerifyTarget(ctx context.Context, request api.CreateVerifyTargetRequestObject) (api.CreateVerifyTargetResponseObject, error) {
	if request.Body == nil {
		return api.CreateVerifyTarget400JSONResponse{
			Code:    "invalid_request",
			Message: i18n.T(ctx, "request body is required", "请求体不能为空"),
		}, nil
	}
	name := strings.TrimSpace(request.Body.Name)
	nameRunes := utf8.RuneCountInString(name)
	if nameRunes < 1 || nameRunes > 100 || hasControlChar(name) {
		return api.CreateVerifyTarget400JSONResponse{
			Code:    "invalid_name",
			Message: i18n.T(ctx, "target name must be 1–100 printable characters", "验证目标名称长度需为 1–100 个可见字符"),
		}, nil
	}
	if !request.Body.AcknowledgeDataCopy {
		return api.CreateVerifyTarget400JSONResponse{
			Code: "data_copy_not_acknowledged",
			Message: i18n.T(ctx,
				"must confirm that decrypted backup data may be temporarily restored on this external PostgreSQL server",
				"必须明确确认：允许将解密后的备份数据临时恢复到此外置 PostgreSQL 实例进行校验"),
		}, nil
	}
	connURI := strings.TrimSpace(request.Body.ConnectionUri)
	if connURI == "" || len(connURI) > 2048 {
		return api.CreateVerifyTarget400JSONResponse{
			Code:    "invalid_uri",
			Message: i18n.T(ctx, "connection URI must be 1–2048 bytes", "连接串长度需在 1–2048 字节以内"),
		}, nil
	}
	ci, err := pgclient.ParseURI(connURI)
	if err != nil {
		return api.CreateVerifyTarget400JSONResponse{
			Code:    "invalid_uri",
			Message: pgclient.SanitizeMessage(err.Error()),
		}, nil
	}
	if err := verifier.ValidateExternalWritableSessionAttrs(ci); err != nil {
		return api.CreateVerifyTarget400JSONResponse{
			Code:    "invalid_uri",
			Message: pgclient.SanitizeMessage(err.Error()),
		}, nil
	}
	allowSameHost := request.Body.AllowSameHost != nil && *request.Body.AllowSameHost
	if !allowSameHost {
		managed, merr := jobs.ListAllActiveDatabaseConns(a.srv.store.DB, a.srv.key)
		if merr != nil {
			a.srv.log.Error("list managed conns for verify target check", "err", merr)
			return api.CreateVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
		}
		if cerr := verifier.CheckSameHostConflict(ctx, ci, managed, nil); cerr != nil {
			return api.CreateVerifyTarget409JSONResponse{
				Code:    "same_host_conflict",
				Message: pgclient.SanitizeMessage(cerr.Error()),
			}, nil
		}
	}

	probeFn := a.srv.probeVerifyTarget
	if probeFn == nil {
		probeFn = verifier.ProbeExternalTarget
	}
	probe, perr := probeFn(ctx, ci)
	if perr != nil {
		return api.CreateVerifyTarget422JSONResponse{
			Code:    "probe_failed",
			Message: pgclient.SanitizeMessage(perr.Error()),
		}, nil
	}

	vt, err := jobs.CreateVerifyTarget(
		a.srv.store.DB, a.srv.key,
		name, connURI, ci.SSLMode,
		probe.ServerVersion, probe.ServerMajor, probe.AvailableExtNames,
		probe.IsSuperuser, allowSameHost, time.Now().Unix(),
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return api.CreateVerifyTarget409JSONResponse{
				Code:    "duplicate_name",
				Message: i18n.T(ctx, "a verify target with this name already exists", "已存在同名的外置验证实例"),
			}, nil
		}
		a.srv.log.Error("create verify target", "err", err)
		return api.CreateVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.CreateVerifyTarget201JSONResponse(verifyTargetToAPI(vt)), nil
}

func (a *apiService) TestVerifyTarget(ctx context.Context, request api.TestVerifyTargetRequestObject) (api.TestVerifyTargetResponseObject, error) {
	vt, err := jobs.GetVerifyTarget(a.srv.store.DB, a.srv.key, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.TestVerifyTarget404JSONResponse{
			Code:    "not_found",
			Message: i18n.T(ctx, "verify target not found", "外置验证实例不存在"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("get verify target for test", "id", request.Id, "err", err)
		return api.TestVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	plainURI, derr := crypto.Decrypt(a.srv.key, vt.ConnEncrypted)
	if derr != nil {
		a.srv.log.Error("decrypt verify target", "id", request.Id, "err", derr)
		return api.TestVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	ci, perr := pgclient.ParseURI(string(plainURI))
	if perr != nil {
		return api.TestVerifyTarget422JSONResponse{
			Code:    "invalid_uri",
			Message: pgclient.SanitizeMessage(perr.Error()),
		}, nil
	}
	if err := verifier.ValidateExternalWritableSessionAttrs(ci); err != nil {
		return api.TestVerifyTarget422JSONResponse{
			Code:    "invalid_uri",
			Message: pgclient.SanitizeMessage(err.Error()),
		}, nil
	}
	if !vt.AllowSameHost {
		managed, merr := jobs.ListAllActiveDatabaseConns(a.srv.store.DB, a.srv.key)
		if merr != nil {
			a.srv.log.Error("list managed conns for verify target test", "id", request.Id, "err", merr)
			return api.TestVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
		}
		if cerr := verifier.CheckSameHostConflict(ctx, ci, managed, nil); cerr != nil {
			return api.TestVerifyTarget422JSONResponse{
				Code:    "same_host_conflict",
				Message: pgclient.SanitizeMessage(cerr.Error()),
			}, nil
		}
	}
	probeFn := a.srv.probeVerifyTarget
	if probeFn == nil {
		probeFn = verifier.ProbeExternalTarget
	}
	probe, prErr := probeFn(ctx, ci)
	if prErr != nil {
		return api.TestVerifyTarget422JSONResponse{
			Code:    "probe_failed",
			Message: pgclient.SanitizeMessage(prErr.Error()),
		}, nil
	}
	if uerr := jobs.UpdateVerifyTargetProbe(a.srv.store.DB, vt.ID, probe.ServerVersion, probe.ServerMajor, probe.AvailableExtNames, probe.IsSuperuser); uerr != nil {
		a.srv.log.Error("update verify target probe", "id", request.Id, "err", uerr)
		return api.TestVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	refreshed, err := jobs.GetVerifyTarget(a.srv.store.DB, a.srv.key, vt.ID)
	if err != nil {
		a.srv.log.Error("reload verify target after probe", "id", request.Id, "err", err)
		return api.TestVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.TestVerifyTarget200JSONResponse(verifyTargetToAPI(refreshed)), nil
}

func (a *apiService) DeleteVerifyTarget(ctx context.Context, request api.DeleteVerifyTargetRequestObject) (api.DeleteVerifyTargetResponseObject, error) {
	err := jobs.DeleteVerifyTarget(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.DeleteVerifyTarget404JSONResponse{
			Code:    "not_found",
			Message: i18n.T(ctx, "verify target not found", "外置验证实例不存在"),
		}, nil
	}
	if errors.Is(err, jobs.ErrInUse) {
		return api.DeleteVerifyTarget409JSONResponse{
			Code:    "in_use",
			Message: i18n.T(ctx, "verify target is still bound to one or more databases", "此外置验证实例仍被数据库引用，请先解绑后再删除"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("delete verify target", "id", request.Id, "err", err)
		return api.DeleteVerifyTarget500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.DeleteVerifyTarget204Response{}, nil
}

func (a *apiService) GetDatabaseVerifyConfig(ctx context.Context, request api.GetDatabaseVerifyConfigRequestObject) (api.GetDatabaseVerifyConfigResponseObject, error) {
	cfg, err := jobs.GetDatabaseVerifyConfig(a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.GetDatabaseVerifyConfig404JSONResponse{
			Code:    "not_found",
			Message: i18n.T(ctx, "database not found", "数据库不存在"),
		}, nil
	}
	if err != nil {
		a.srv.log.Error("get database verify config", "db", request.Id, "err", err)
		return api.GetDatabaseVerifyConfig500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetDatabaseVerifyConfig200JSONResponse{
		Mode:     api.VerifyMode(cfg.Mode),
		TargetId: cfg.TargetID,
	}, nil
}

func (a *apiService) PutDatabaseVerifyConfig(ctx context.Context, request api.PutDatabaseVerifyConfigRequestObject) (api.PutDatabaseVerifyConfigResponseObject, error) {
	if request.Body == nil {
		return api.PutDatabaseVerifyConfig400JSONResponse{
			Code:    "invalid_request",
			Message: i18n.T(ctx, "request body is required", "请求体不能为空"),
		}, nil
	}
	cfg, err := jobs.SetDatabaseVerifyConfig(a.srv.store.DB, request.Id, string(request.Body.Mode), request.Body.TargetId)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.PutDatabaseVerifyConfig404JSONResponse{
			Code:    "not_found",
			Message: i18n.T(ctx, "database not found", "数据库不存在"),
		}, nil
	}
	if err != nil {
		return api.PutDatabaseVerifyConfig400JSONResponse{
			Code:    "invalid_verify_config",
			Message: pgclient.SanitizeMessage(err.Error()),
		}, nil
	}
	return api.PutDatabaseVerifyConfig200JSONResponse{
		Mode:     api.VerifyMode(cfg.Mode),
		TargetId: cfg.TargetID,
	}, nil
}
