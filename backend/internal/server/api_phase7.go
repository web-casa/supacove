package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/web-casa/supacove/backend/internal/api"
	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/i18n"
	"github.com/web-casa/supacove/backend/internal/jobs"
	"github.com/web-casa/supacove/backend/internal/netguard"
	"github.com/web-casa/supacove/backend/internal/outbox"
	"github.com/web-casa/supacove/backend/internal/scheduler"
)

// Phase 7 API surface: schedule/heartbeat configuration, webhook CRUD with
// a synchronous test delivery, the notification outbox view, and the
// overview protection states. All authenticated by the default-deny guard.

// ValidateWebhookURL enforces the SSRF boundary at configuration time:
// http/https only, no link-local or cloud metadata hosts/literals.
// Delivery-time dial control (outbox.DeliveryClient) re-checks every resolution.
func ValidateWebhookURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "***" || strings.HasSuffix(trimmed, "/***") {
		return errors.New("redacted placeholder URL cannot be submitted; enter a full URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("URL scheme must be http or https")
	}
	if u.Host == "" {
		return errors.New("URL must include a host")
	}
	host := u.Hostname()
	if err := netguard.CheckHost(host); err != nil {
		return errors.New("link-local and cloud metadata addresses are not allowed")
	}
	return nil
}

func validateWebhookURL(raw string) error { return ValidateWebhookURL(raw) }

// --- schedule / heartbeat ---

func (a *apiService) scheduleToAPI(c *jobs.ScheduleConfig) api.ScheduleConfig {
	out := api.ScheduleConfig{
		DatabaseId:           c.DatabaseID,
		CronTz:               c.CronTZ,
		MaxAgeHours:          c.MaxAgeHours,
		Paused:               c.Paused,
		HeartbeatPeriodHours: c.HeartbeatPeriodHours,
		HeartbeatGraceHours:  c.HeartbeatGraceHours,
	}
	if c.CronExpr != "" {
		out.CronExpr = &c.CronExpr
	}
	if c.HeartbeatURL != "" {
		masked := a.maskStoredURL(c.HeartbeatURL)
		out.HeartbeatUrl = &masked
	}
	if c.LastScheduledAt > 0 {
		v := c.LastScheduledAt
		out.LastScheduledAt = &v
	}
	if c.LastHeartbeatAt > 0 {
		v := c.LastHeartbeatAt
		out.LastHeartbeatAt = &v
	}
	return out
}

func (a *apiService) maskStoredURL(stored string) string {
	if stored == "" || stored == "-" {
		return stored
	}
	plain, err := crypto.DecryptSecretString(a.srv.key, stored)
	if err != nil {
		return "***"
	}
	return crypto.MaskURL(plain)
}

func (a *apiService) GetDatabaseSchedule(ctx context.Context, request api.GetDatabaseScheduleRequestObject) (api.GetDatabaseScheduleResponseObject, error) {
	c, err := jobs.GetSchedule(ctx, a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrDatabaseNotFound) {
		return api.GetDatabaseSchedule404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "database not found", "数据库不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get schedule", "err", err)
		return api.GetDatabaseSchedule500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	return api.GetDatabaseSchedule200JSONResponse(a.scheduleToAPI(c)), nil
}

func (a *apiService) PutDatabaseSchedule(ctx context.Context, request api.PutDatabaseScheduleRequestObject) (api.PutDatabaseScheduleResponseObject, error) {
	body := request.Body
	if body == nil {
		return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "request body required", "缺少请求体")}, nil
	}
	// Pre-validate stateless request fields before opening the DB write tx.
	if body.CronExpr != nil {
		expr := strings.TrimSpace(*body.CronExpr)
		if len(expr) > 100 {
			return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "cronExpr too long", "cronExpr 过长")}, nil
		}
		if err := scheduler.ValidateCronExpr(expr); err != nil {
			return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: cronMsg(ctx, err)}, nil
		}
	}
	if body.CronTz != nil {
		tz := strings.TrimSpace(*body.CronTz)
		if tz == "" {
			tz = "UTC"
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "unknown IANA timezone: ", "未知 IANA 时区：") + tz}, nil
		}
	}
	if body.MaxAgeHours != nil && (*body.MaxAgeHours < 0 || *body.MaxAgeHours > 8760) {
		return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "maxAgeHours must be 0-8760", "maxAgeHours 需在 0–8760 之间")}, nil
	}
	if body.HeartbeatPeriodHours != nil && (*body.HeartbeatPeriodHours < 0 || *body.HeartbeatPeriodHours > 8760) {
		return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "heartbeatPeriodHours must be 0-8760", "heartbeatPeriodHours 需在 0–8760 之间")}, nil
	}
	if body.HeartbeatGraceHours != nil && (*body.HeartbeatGraceHours < 0 || *body.HeartbeatGraceHours > 8760) {
		return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "heartbeatGraceHours must be 0-8760", "heartbeatGraceHours 需在 0–8760 之间")}, nil
	}

	var (
		saved    jobs.ScheduleConfig
		badReq   string
		internal bool
	)
	err := jobs.UpdateScheduleTx(ctx, a.srv.store.DB, request.Id, func(c *jobs.ScheduleConfig) error {
		if body.CronExpr != nil {
			c.CronExpr = strings.TrimSpace(*body.CronExpr)
		}
		if body.CronTz != nil {
			tz := strings.TrimSpace(*body.CronTz)
			if tz == "" {
				tz = "UTC"
			}
			c.CronTZ = tz
		}
		if body.MaxAgeHours != nil {
			c.MaxAgeHours = *body.MaxAgeHours
		}
		if body.Paused != nil {
			c.Paused = *body.Paused
		}
		if body.HeartbeatUrl != nil {
			hb := strings.TrimSpace(*body.HeartbeatUrl)
			if hb != "-" && hb != "" {
				if len(hb) > 500 {
					badReq = i18n.T(ctx, "heartbeatUrl too long", "heartbeatUrl 过长")
					return errScheduleValidation
				}
				if strings.HasSuffix(hb, "/***") || (c.HeartbeatURL != "" && hb == a.maskStoredURL(c.HeartbeatURL)) {
					badReq = i18n.T(ctx, "heartbeatUrl looks redacted; omit heartbeatUrl to keep the current URL or enter a new full URL", "heartbeatUrl 为脱敏占位值；保持原值请留空/省略该字段，或输入新的完整 URL")
					return errScheduleValidation
				}
				if err := validateWebhookURL(hb); err != nil {
					badReq = i18n.T(ctx, "heartbeatUrl: ", "heartbeatUrl：") + webhookURLMsg(ctx, err)
					return errScheduleValidation
				}
				enc, encErr := crypto.EncryptSecretString(a.srv.key, hb)
				if encErr != nil {
					a.srv.log.Error("encrypt heartbeat url", "err", encErr)
					internal = true
					return encErr
				}
				c.HeartbeatURL = enc
			} else {
				c.HeartbeatURL = hb
			}
		}
		if body.HeartbeatPeriodHours != nil {
			c.HeartbeatPeriodHours = *body.HeartbeatPeriodHours
		}
		if body.HeartbeatGraceHours != nil {
			c.HeartbeatGraceHours = *body.HeartbeatGraceHours
		}
		if c.HeartbeatURL != "" && c.HeartbeatURL != "-" && c.HeartbeatPeriodHours == 0 {
			badReq = i18n.T(ctx, "heartbeatPeriodHours is required when a heartbeatUrl is set (the dead-man switch needs an expected period)", "设置了心跳 URL 时必须提供 heartbeatPeriodHours（死人开关需要期望周期）")
			return errScheduleValidation
		}
		saved = *c
		return nil
	})
	if errors.Is(err, jobs.ErrDatabaseNotFound) {
		return api.PutDatabaseSchedule404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "database not found", "数据库不存在")}, nil
	}
	if errors.Is(err, errScheduleValidation) {
		return api.PutDatabaseSchedule400JSONResponse{Code: "invalid_request", Message: badReq}, nil
	}
	if err != nil {
		if !internal {
			a.srv.log.Error("update schedule", "err", err)
		}
		return api.PutDatabaseSchedule500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	// Reload last_scheduled_at updated inside UpdateScheduleTx for response accuracy.
	if fresh, ferr := jobs.GetSchedule(ctx, a.srv.store.DB, request.Id); ferr == nil {
		saved = *fresh
	}
	a.srv.log.Info("schedule updated", "database_id", request.Id,
		"cron", saved.CronExpr != "", "max_age", saved.MaxAgeHours, "heartbeat", saved.HeartbeatURL != "")
	return api.PutDatabaseSchedule200JSONResponse(a.scheduleToAPI(&saved)), nil
}

var errScheduleValidation = errors.New("schedule validation failed")

// --- webhooks ---

func (a *apiService) webhookToAPI(w *jobs.WebhookRecord) api.Webhook {
	events := make([]api.WebhookEvents, 0, len(w.Events))
	for _, e := range w.Events {
		events = append(events, api.WebhookEvents(e))
	}
	return api.Webhook{
		Id:        w.ID,
		Name:      w.Name,
		Url:       a.maskStoredURL(w.URL),
		Events:    events,
		CreatedAt: w.CreatedAt,
	}
}

func (a *apiService) ListWebhooks(ctx context.Context, _ api.ListWebhooksRequestObject) (api.ListWebhooksResponseObject, error) {
	ws, err := jobs.ListWebhooks(ctx, a.srv.store.DB)
	if err != nil {
		a.srv.log.Error("list webhooks", "err", err)
		return api.ListWebhooks500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	out := make([]api.Webhook, 0, len(ws))
	for i := range ws {
		out = append(out, a.webhookToAPI(&ws[i]))
	}
	return api.ListWebhooks200JSONResponse{Webhooks: out}, nil
}

func webhookEventsFromAPI(items *[]api.WebhookCreateEvents) []string {
	if items == nil {
		return nil
	}
	out := make([]string, 0, len(*items))
	for _, e := range *items {
		out = append(out, string(e))
	}
	return out
}

func (a *apiService) CreateWebhook(ctx context.Context, request api.CreateWebhookRequestObject) (api.CreateWebhookResponseObject, error) {
	body := request.Body
	if body == nil {
		return api.CreateWebhook400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "request body required", "缺少请求体")}, nil
	}
	if len(body.Url) > 500 {
		return api.CreateWebhook400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "url too long", "url 过长")}, nil
	}
	if err := validateWebhookURL(body.Url); err != nil {
		return api.CreateWebhook400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "url: ", "url：") + webhookURLMsg(ctx, err)}, nil
	}
	encURL, err := crypto.EncryptSecretString(a.srv.key, body.Url)
	if err != nil {
		a.srv.log.Error("encrypt webhook url", "err", err)
		return api.CreateWebhook500JSONResponse{InternalJSONResponse: api.InternalJSONResponse{Code: "internal", Message: i18n.T(ctx, "internal server error", "服务器内部错误")}}, nil
	}
	w, err := jobs.CreateWebhook(ctx, a.srv.store.DB, body.Name, encURL, webhookEventsFromAPI(body.Events))
	switch {
	case err == nil:
	case errors.Is(err, jobs.ErrWebhookNameExists):
		// The sentinel's text is fixed English; localize the response here.
		return api.CreateWebhook409JSONResponse{Code: "name_exists", Message: i18n.T(ctx, "a webhook with this name already exists", "同名 webhook 已存在")}, nil
	default:
		return api.CreateWebhook400JSONResponse{Code: "invalid_request", Message: webhookCreateMsg(ctx, err)}, nil
	}
	a.srv.log.Info("webhook created", "id", w.ID, "name", w.Name)
	return api.CreateWebhook201JSONResponse(a.webhookToAPI(w)), nil
}

func (a *apiService) TestWebhookById(ctx context.Context, request api.TestWebhookByIdRequestObject) (api.TestWebhookByIdResponseObject, error) {
	w, err := jobs.GetWebhookByID(ctx, a.srv.store.DB, request.Id)
	if errors.Is(err, jobs.ErrNotFound) {
		return api.TestWebhookById404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "webhook not found", "webhook 不存在")}, nil
	}
	if err != nil {
		a.srv.log.Error("get webhook for test", "err", err)
		return api.TestWebhookById500JSONResponse{InternalJSONResponse: api.InternalJSONResponse{Code: "internal", Message: i18n.T(ctx, "internal server error", "服务器内部错误")}}, nil
	}
	rawURL, err := crypto.DecryptSecretString(a.srv.key, w.URL)
	if err != nil {
		a.srv.log.Error("decrypt webhook url for test", "webhook_id", w.ID, "err", err)
		detail := i18n.T(ctx, "stored webhook URL could not be decrypted; delete and re-create this webhook", "已保存的 webhook URL 解密失败；请删除后重新创建")
		return api.TestWebhookById422JSONResponse{Delivered: false, Detail: &detail}, nil
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"event": "webhook_test", "name": w.Name, "sent_at": time.Now().Unix(),
	})
	if err != nil {
		return api.TestWebhookById500JSONResponse{InternalJSONResponse: api.InternalJSONResponse{Code: "internal", Message: i18n.T(ctx, "internal server error", "服务器内部错误")}}, nil
	}
	delivered, detail := a.srv.testWebhookDelivery(ctx, rawURL, "webhook_test", "test-"+time.Now().UTC().Format("20060102T150405.000000000"), string(payloadBytes))
	res := api.WebhookTestResult{Delivered: delivered}
	if detail != "" {
		localized := deliveryDetailMsg(ctx, detail)
		res.Detail = &localized
	}
	if !delivered {
		return api.TestWebhookById422JSONResponse(res), nil
	}
	return api.TestWebhookById200JSONResponse(res), nil
}

func (a *apiService) DeleteWebhook(ctx context.Context, request api.DeleteWebhookRequestObject) (api.DeleteWebhookResponseObject, error) {
	err := jobs.DeleteWebhook(ctx, a.srv.store.DB, request.Id)
	switch {
	case err == nil:
		return api.DeleteWebhook204Response{}, nil
	case errors.Is(err, jobs.ErrNotFound):
		return api.DeleteWebhook404JSONResponse{Code: "not_found", Message: i18n.T(ctx, "webhook not found", "webhook 不存在")}, nil
	default:
		a.srv.log.Error("delete webhook", "err", err)
		return api.DeleteWebhook500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
}

// TestWebhook delivers a test event SYNCHRONOUSLY so the admin sees the
// result immediately. It uses the same URL validation and the same
// link-local-denying transport as real deliveries.
func (a *apiService) TestWebhook(ctx context.Context, request api.TestWebhookRequestObject) (api.TestWebhookResponseObject, error) {
	body := request.Body
	if body == nil || body.Url == "" {
		return api.TestWebhook400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "url is required", "url 为必填项")}, nil
	}
	if len(body.Url) > 500 {
		return api.TestWebhook400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "url too long", "url 过长")}, nil
	}
	if err := validateWebhookURL(body.Url); err != nil {
		return api.TestWebhook400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "url: ", "url：") + webhookURLMsg(ctx, err)}, nil
	}
	name := body.Name
	if name == "" {
		name = "test"
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"event": "webhook_test", "name": name, "sent_at": time.Now().Unix(),
	})
	if err != nil {
		return api.TestWebhook400JSONResponse{Code: "invalid_request", Message: i18n.T(ctx, "name produced invalid JSON", "name 生成的 JSON 无效")}, nil
	}
	delivered, detail := a.srv.testWebhookDelivery(ctx, body.Url, "webhook_test", "test-"+time.Now().UTC().Format("20060102T150405.000000000"), string(payloadBytes))
	res := api.WebhookTestResult{Delivered: delivered}
	if detail != "" {
		localized := deliveryDetailMsg(ctx, detail)
		res.Detail = &localized
	}
	if !delivered {
		return api.TestWebhook422JSONResponse(res), nil
	}
	return api.TestWebhook200JSONResponse(res), nil
}

// --- notifications (outbox view) ---

func (a *apiService) ListNotifications(ctx context.Context, request api.ListNotificationsRequestObject) (api.ListNotificationsResponseObject, error) {
	limit := 50
	if request.Params.Limit != nil {
		limit = *request.Params.Limit
	}
	entries, err := outbox.List(ctx, a.srv.store.DB, limit)
	if err != nil {
		a.srv.log.Error("list notifications", "err", err)
		return api.ListNotifications500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	out := make([]api.Notification, 0, len(entries))
	for _, e := range entries {
		n := api.Notification{
			Id:           e.ID,
			EventId:      e.EventID,
			EventType:    api.NotificationEventType(e.EventType),
			DatabaseName: e.DatabaseName,
			State:        api.NotificationState(e.State),
			Attempts:     e.Attempts,
			CreatedAt:    e.CreatedAt,
		}
		if e.LastError != "" {
			le := e.LastError
			n.LastError = &le
		}
		if e.DeliveredAt != nil {
			n.DeliveredAt = e.DeliveredAt
		}
		out = append(out, n)
	}
	return api.ListNotifications200JSONResponse{Notifications: out}, nil
}

// --- overview (Phase 7 task 4) ---

func (a *apiService) GetOverview(ctx context.Context, _ api.GetOverviewRequestObject) (api.GetOverviewResponseObject, error) {
	now := time.Now()
	entries, err := jobs.Overview(ctx, a.srv.store.DB, now,
		func(expr, tz string, lastScheduled int64, now time.Time) bool {
			return scheduler.DueNow(expr, tz, lastScheduled, now)
		})
	if err != nil {
		a.srv.log.Error("overview", "err", err)
		return api.GetOverview500JSONResponse{InternalJSONResponse: api.InternalJSONResponse{Code: "internal", Message: i18n.T(ctx, "internal server error", "服务器内部错误")}}, nil
	}
	out := make([]api.OverviewEntry, 0, len(entries))
	for _, e := range entries {
		o := api.OverviewEntry{
			DatabaseId: e.DatabaseID,
			Name:       e.Name,
			Platform:   api.OverviewEntryPlatform(e.Platform),
			State:      api.OverviewEntryState(e.State),
		}
		paused := e.SchedulePaused
		o.SchedulePaused = &paused
		due := e.ScheduleDue
		o.ScheduleDue = &due
		maxAge := e.MaxAgeHours
		o.MaxAgeHours = &maxAge
		if e.LastSuccessAt > 0 {
			v := e.LastSuccessAt
			o.LastSuccessAt = &v
			age := e.LastSuccessAgeHours
			o.LastSuccessAgeHours = &age
		}
		if e.LastSuccessVerifyState != "" {
			v := api.OverviewEntryLastSuccessVerifyStatus(e.LastSuccessVerifyState)
			o.LastSuccessVerifyStatus = &v
		}
		if e.LastJobStatus != "" {
			v := api.OverviewEntryLastJobStatus(e.LastJobStatus)
			o.LastJobStatus = &v
		}
		out = append(out, o)
	}
	return api.GetOverview200JSONResponse{Databases: out}, nil
}

// testWebhookDelivery performs one synchronous webhook delivery with the
// shared SSRF-bounded client. Returns (delivered, humanDetail); the detail
// never embeds the URL.
func (s *Server) testWebhookDelivery(ctx context.Context, url, eventType, eventID, payload string) (bool, string) {
	client := s.webhookClient
	if client == nil {
		client = outbox.DeliveryClient(10 * time.Second)
		defer client.CloseIdleConnections()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		return false, "request build failed"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Supacove-Event", eventType)
	req.Header.Set("X-Supacove-Event-ID", eventID)
	// Mirror the production delivery (outbox.post): legacy names stay during
	// the rename transition so a receiver that matches on them behaves the
	// same for test and real deliveries. Remove two tagged releases after
	// the rename ships (docs/rename-supabackup-to-supacove-plan.md §4.4 —
	// file the removal issue when the first post-rename tag ships).
	req.Header.Set("X-Supabackup-Event", eventType)
	req.Header.Set("X-Supabackup-Event-ID", eventID)
	resp, err := client.Do(req)
	if err != nil {
		s.log.Error("webhook test delivery failed", "err_type", fmt.Sprintf("%T", err))
		return false, "delivery failed (network or refused destination; see server log)"
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 400 {
		return false, fmt.Sprintf("receiver returned status %d", resp.StatusCode)
	}
	return true, ""
}

// GetStats serves the Phase-8 dashboard statistics: job outcomes, success
// rate, the three volume metrics (source DB physical size, dump archive,
// age ciphertext), and entity counts. The source-size total sums the NEWEST
// known value per database (older backups of the same database would double
// count a size that only has a current meaning).
func (a *apiService) GetStats(ctx context.Context, _ api.GetStatsRequestObject) (api.GetStatsResponseObject, error) {
	tx, err := a.srv.store.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		a.srv.log.Error("stats tx begin", "err", err)
		return api.GetStats500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	defer tx.Rollback()

	var total, succeeded, failed, canceled int64
	var avgDur sql.NullFloat64
	var totalArtifact, totalDump int64
	var exportOK, remoteOK, remoteFailed, vOK, vBad, terminal int64
	var lastSuccess int64
	// Single pass over terminal jobs guarantees cross-metric consistency and
	// halves full-table scan cost.
	err = tx.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN status = 'succeeded' THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'canceled' THEN 1 END), 0),
		       AVG(CASE WHEN status = 'succeeded' AND duration_secs > 0 THEN duration_secs END),
		       COALESCE(SUM(CASE WHEN status = 'succeeded' THEN artifact_size END), 0),
		       COALESCE(SUM(CASE WHEN (status = 'succeeded' OR
		                               (status = 'failed' AND error_class = 'storage_upload'))
		                          AND started_at IS NOT NULL THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN remote_state IN ('committed','deleted') THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'failed' AND error_class = 'storage_upload' THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'succeeded' AND verify_status = 'verified' THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'succeeded' AND verify_status IN ('failed','unsupported') THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN started_at IS NOT NULL THEN 1 END), 0),
		       COALESCE(MAX(CASE WHEN status = 'succeeded' THEN finished_at END), 0)
		FROM jobs WHERE status NOT IN ('pending','running')`).
		Scan(&total, &succeeded, &failed, &canceled, &avgDur, &totalArtifact,
			&exportOK, &remoteOK, &remoteFailed, &vOK, &vBad, &terminal, &lastSuccess)
	if err != nil {
		a.srv.log.Error("stats query", "err", err)
		return api.GetStats500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	err = tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(dump_size), 0) FROM backup_stats WHERE dump_size > 0`).
		Scan(&totalDump)
	if err != nil {
		a.srv.log.Error("stats dump-size query", "err", err)
		return api.GetStats500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}
	rate := func(part, whole int64) *float64 {
		if whole <= 0 {
			return nil
		}
		v := float64(part) / float64(whole) * 100
		return &v
	}
	successRate := rate(succeeded, total)

	var nDelivered, nDead int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN state = 'delivered' THEN 1 END), 0),
		       COALESCE(SUM(CASE WHEN state = 'dead' THEN 1 END), 0)
		FROM notification_outbox`).Scan(&nDelivered, &nDead); err != nil {
		a.srv.log.Error("stats notify segment query", "err", err)
		return api.GetStats500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}

	var dbCount, destCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM databases WHERE deleted_at IS NULL),
		        (SELECT COUNT(*) FROM destinations WHERE deleted_at IS NULL)`).
		Scan(&dbCount, &destCount); err != nil {
		a.srv.log.Error("stats counts query", "err", err)
		return api.GetStats500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}

	var totalSource int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(j2.source_db_bytes), 0)
		FROM (SELECT database_id, MAX(id) AS mid FROM jobs
		      WHERE status = 'succeeded' AND source_db_bytes > 0
		      GROUP BY database_id) m
		JOIN jobs j2 ON j2.id = m.mid`).Scan(&totalSource); err != nil {
		a.srv.log.Error("stats source-size query", "err", err)
		return api.GetStats500JSONResponse{InternalJSONResponse: internalBody(ctx)}, nil
	}

	var avg *float64
	if avgDur.Valid {
		v := avgDur.Float64
		avg = &v // no measured rows → null (unknown), never a fake 0.0s
	}
	last := lastSuccess
	uptime := int64(time.Since(a.srv.started).Seconds())
	out := api.GetStats200JSONResponse{
		TotalJobs:          total,
		Succeeded:          succeeded,
		Failed:             failed,
		Canceled:           canceled,
		SuccessRate:        successRate,
		AvgDurationSecs:    avg,
		TotalArtifactBytes: totalArtifact,
		TotalDumpBytes:     &totalDump,
		TotalSourceBytes:   &totalSource,
		LastSuccessAt:      &last,
		Databases:          dbCount,
		Destinations:       destCount,
		UptimeSeconds:      &uptime,
	}
	out.ExportSuccessRate = rate(exportOK, terminal)
	out.RemoteSuccessRate = rate(remoteOK, remoteOK+remoteFailed)
	out.VerifySuccessRate = rate(vOK, vOK+vBad)
	out.NotifySuccessRate = rate(nDelivered, nDelivered+nDead)
	return out, nil
}
