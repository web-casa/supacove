// Package outbox implements the transactional notification outbox
// (dev-plan Phase 7 task 1, review P1-12): notifications are recorded in
// the SAME SQLite transaction as the state change that produced them, then
// delivered asynchronously with bounded exponential backoff. A crash after
// commit never loses a notification; a webhook outage never blocks or
// rolls back a backup.
//
// Delivery semantics:
//   - event_id is the dedup key (UNIQUE): re-enqueueing the same event is a
//     no-op, so polling detectors (freshness checks) can fire every tick.
//   - At-least-once delivery to every webhook subscribed to the event type;
//     receivers must tolerate duplicates.
//   - attempts cap → state 'dead' (visible, never silently dropped).
//   - Rows stuck in 'delivering' after a crash are reset to 'pending' at
//     startup (recovery convergence).
package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/web-casa/supacove/backend/internal/crypto"
	"github.com/web-casa/supacove/backend/internal/netguard"
	"github.com/web-casa/supacove/backend/internal/redact"
)

// Event types (also the webhook subscription keys in webhooks.events).
const (
	EventBackupFailed       = "backup_failed"
	EventBackupExpired      = "backup_expired"
	EventVerificationFailed = "verification_failed"
)

// States.
const (
	StatePending    = "pending"
	StateDelivering = "delivering"
	StateDelivered  = "delivered"
	StateDead       = "dead"
)

// MaxAttempts bounds delivery retries before an entry goes dead.
const MaxAttempts = 5

// Event is one notification to deliver.
type Event struct {
	EventID      string // dedup key, e.g. "backup_failed:job:42"
	EventType    string // one of the Event* constants
	DatabaseID   int64
	DatabaseName string
	Payload      map[string]any
}

// dbExec is the shared *sql.DB / *sql.Tx interface (same-transaction enqueue).
type dbExec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// EnqueueTx records a notification within the CALLER's transaction, so the
// notification commits atomically with the state change that caused it.
// Duplicate event_ids are silently ignored (idempotent detectors).
func EnqueueTx(ctx context.Context, dbh dbExec, e Event, now time.Time) error {
	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	_, err = dbh.ExecContext(ctx, `
		INSERT INTO notification_outbox
		      (event_id, event_type, database_id, database_name, payload,
		       state, attempts, next_attempt_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
		ON CONFLICT(event_id) DO NOTHING`,
		e.EventID, e.EventType, nullID(e.DatabaseID), e.DatabaseName,
		string(payload), StatePending, now.Unix(), now.Unix())
	return err
}

// Enqueue is the non-transactional convenience form for callers outside a
// state-changing transaction (e.g. manual test events).
func Enqueue(ctx context.Context, dbh *sql.DB, e Event, now time.Time) error {
	return EnqueueTx(ctx, dbh, e, now)
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// Backoff returns the delay before attempt n+1 (n starts at 1): 30s, 60s,
// 120s, 240s, capped at 1h.
func Backoff(attempts int) time.Duration {
	d := 30 * time.Second
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= time.Hour {
			return time.Hour
		}
	}
	return d
}

// WebhookTarget is one delivery destination. Events is the subscription CSV.
type WebhookTarget struct {
	ID         int64
	Name       string
	URL        string
	Events     string
	decryptErr error
}

// Notifier delivers outbox entries to the configured webhooks.
type Notifier struct {
	store    *sql.DB
	log      *slog.Logger
	interval time.Duration
	client   *http.Client
	key      []byte // optional master key for decrypting enc:v1: webhook URLs
	// backoff computes the delay after attempt n (n starts at 1). A field so
	// tests can accelerate the schedule; production uses Backoff.
	backoff  func(attempts int) time.Duration
	mu       sync.Mutex
	started  bool
	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
}

// SetEncryptionKey configures the master key used to decrypt stored enc:v1:
// webhook URLs at delivery time.
func (n *Notifier) SetEncryptionKey(key []byte) {
	n.key = key
}

// New creates a Notifier. The HTTP client denies link-local destinations
// (cloud metadata endpoints) at dial time; loopback/private targets stay
// allowed — self-hosted receivers on the LAN are legitimate (dev-plan P5
// SSRF boundary: 默认拒绝 metadata/link-local).
func New(store *sql.DB, log *slog.Logger, interval time.Duration) *Notifier {
	return &Notifier{
		store:    store,
		log:      log,
		interval: interval,
		client:   DeliveryClient(10 * time.Second),
		backoff:  Backoff,
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// DeliveryClient returns the shared webhook HTTP client: bounded timeout,
// no redirects (prevents forwarding alert payloads or downgrading POST to
// GET), and a dial-time control that refuses link-local and cloud metadata
// destinations fail-closed without secondary DNS lookups.
func DeliveryClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
				Control:   netguard.DialControl,
			}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
			IdleConnTimeout:       60 * time.Second,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
		},
	}
}

// Start launches the delivery loop and performs crash convergence:
// entries stuck in 'delivering' from a previous process go back to
// 'pending' so they are re-delivered (at-least-once).
func (n *Notifier) Start(ctx context.Context) {
	n.mu.Lock()
	if n.started {
		n.mu.Unlock()
		return
	}
	n.started = true
	n.mu.Unlock()

	n.recoverStuck(ctx)
	go func() {
		defer close(n.done)
		defer func() {
			if rec := recover(); rec != nil {
				n.log.Error("notifier panic recovered", "panic", rec)
			}
		}()
		ticker := time.NewTicker(n.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-n.stopCh:
				return
			case <-ticker.C:
				n.deliverDue(ctx)
			}
		}
	}()
}

// Stop terminates the loop and waits for the current pass to finish. Safe to
// call multiple times or when Start was never called.
func (n *Notifier) Stop() {
	n.mu.Lock()
	wasStarted := n.started
	n.mu.Unlock()
	n.stopOnce.Do(func() {
		close(n.stopCh)
	})
	if wasStarted {
		<-n.done
	}
}

// recoverStuck resets 'delivering' rows to 'pending' (crash convergence).
func (n *Notifier) recoverStuck(ctx context.Context) {
	res, err := n.store.ExecContext(ctx, `
		UPDATE notification_outbox SET state = 'pending',
		       next_attempt_at = strftime('%s','now')
		WHERE state = 'delivering'`)
	if err != nil {
		n.log.Error("outbox stuck-state recovery failed", "err", err)
		return
	}
	if rn, _ := res.RowsAffected(); rn > 0 {
		n.log.Warn("outbox: reset entries stuck in delivering from a previous crash", "count", rn)
	}
}

// deliverDue claims and delivers up to a bounded batch of due entries.
// The claim (pending→delivering) is a single conditional UPDATE ... RETURNING,
// so concurrent passes cannot double-deliver.
func (n *Notifier) deliverDue(ctx context.Context) {
	n.recoverExpiredLeases(ctx)
	for range 10 {
		claimed, err := n.claimOne(ctx)
		if err != nil {
			n.log.Error("outbox claim failed", "err", err)
			return
		}
		if claimed == nil {
			return // nothing due
		}
		n.deliver(ctx, claimed)
	}
}

// entry is one claimed outbox row.
type entry struct {
	id               int64
	eventID          string
	eventType        string
	payload          []byte
	attempts         int
	deliveredTargets string
}

func (n *Notifier) claimOne(ctx context.Context) (*entry, error) {
	tx, err := n.store.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	row := tx.QueryRowContext(ctx, `
		UPDATE notification_outbox SET state = 'delivering',
		       next_attempt_at = strftime('%s','now') + ?1
		WHERE id = (
			SELECT id FROM notification_outbox
			WHERE state = 'pending' AND next_attempt_at <= strftime('%s','now')
			ORDER BY id LIMIT 1
		)
		RETURNING id, event_id, event_type, payload, attempts, COALESCE(delivered_targets,'')`, int64(deliveryLease.Seconds()))
	e := &entry{}
	var payload string
	if err := row.Scan(&e.id, &e.eventID, &e.eventType, &payload, &e.attempts, &e.deliveredTargets); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	e.payload = []byte(payload)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return e, nil
}

// deliver posts the entry to every webhook subscribed to its event type that
// has not already succeeded on a previous attempt. Targets run with bounded
// concurrency (max 4) so one slow receiver does not head-of-line block healthy
// receivers, and partial-success target IDs are persisted atomically with the
// retry update so healthy receivers are not spammed on retries.
func (n *Notifier) deliver(ctx context.Context, e *entry) {
	targets, err := n.targets(ctx, e.eventType)
	if err != nil {
		n.log.Error("outbox target query failed", "err", err)
		n.fail(ctx, e, "target query failed", e.deliveredTargets)
		return
	}
	if len(targets) == 0 {
		n.succeed(ctx, e)
		return
	}
	alreadyDone := parseTargetSet(e.deliveredTargets)
	pendingTargets := make([]WebhookTarget, 0, len(targets))
	for _, t := range targets {
		if !alreadyDone[t.ID] {
			pendingTargets = append(pendingTargets, t)
		}
	}
	if len(pendingTargets) == 0 {
		n.succeed(ctx, e)
		return
	}

	type targetOutcome struct {
		id   int64
		name string
		err  error
	}
	const maxParallel = 4
	sem := make(chan struct{}, maxParallel)
	outcomes := make([]targetOutcome, len(pendingTargets))
	var wg sync.WaitGroup
	for i, t := range pendingTargets {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, tgt WebhookTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			if tgt.decryptErr != nil {
				outcomes[idx] = targetOutcome{id: tgt.ID, name: tgt.Name, err: tgt.decryptErr}
				return
			}
			err := n.post(ctx, tgt, e.eventType, e.eventID, string(e.payload))
			outcomes[idx] = targetOutcome{id: tgt.ID, name: tgt.Name, err: err}
		}(i, t)
	}
	wg.Wait()

	sort.Slice(outcomes, func(i, j int) bool { return outcomes[i].id < outcomes[j].id })
	var failures []string
	for _, o := range outcomes {
		if o.err != nil {
			// Never log the URL (bearer credential); name + category only.
			n.log.Error("webhook delivery failed", "name", o.name,
				"event", e.eventType, "err_type", fmt.Sprintf("%T", o.err))
			failures = append(failures, o.name+": "+errCategory(o.err))
		} else {
			alreadyDone[o.id] = true
		}
	}
	if len(failures) > 0 {
		n.fail(ctx, e, strings.Join(failures, "; "), formatTargetSet(alreadyDone))
		return
	}
	n.succeed(ctx, e)
}

func parseTargetSet(csv string) map[int64]bool {
	set := make(map[int64]bool)
	for tok := range strings.SplitSeq(csv, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if id, err := strconv.ParseInt(tok, 10, 64); err == nil && id > 0 {
			set[id] = true
		}
	}
	return set
}

func formatTargetSet(set map[int64]bool) string {
	if len(set) == 0 {
		return ""
	}
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

// post sends one delivery carrying the event type and the STABLE event id
// (round-1 review P2-01: receivers dedup retries/replays by event id; the
// X-Supacove-Event headers carry them now, and the legacy X-Supabackup-Event
// names are preserved for existing receivers during the rename transition).
// The response body is drained with a hard cap (never trust a receiver to
// be small).
func (n *Notifier) post(ctx context.Context, t WebhookTarget, eventType, eventID, payload string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.URL, strings.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Supacove-Event", eventType)
	req.Header.Set("X-Supacove-Event-ID", eventID)
	// Legacy header names from before the supabackup->supacove rename: kept
	// so existing receivers keep matching during the transition. Remove two
	// tagged releases after the rename ships
	// (docs/rename-supabackup-to-supacove-plan.md §4.4 — file the removal
	// issue when the first post-rename tag ships).
	req.Header.Set("X-Supabackup-Event", eventType)
	req.Header.Set("X-Supabackup-Event-ID", eventID)
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Drain with a cap so a hostile receiver cannot balloon memory.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("receiver returned status %d", resp.StatusCode)
	}
	return nil
}

func (n *Notifier) succeed(ctx context.Context, e *entry) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	execRetry(writeCtx, n.store, `
		UPDATE notification_outbox SET state = 'delivered',
		       delivered_at = strftime('%s','now'), last_error = '', delivered_targets = ''
		WHERE id = ? AND state = 'delivering'`, []any{e.id},
		func(err error) { n.log.Error("outbox delivered-state write failed", "id", e.id, "err", err) })
}

// fail schedules the retry with backoff, or kills the entry after the cap,
// atomically persisting the set of target IDs that already succeeded.
func (n *Notifier) fail(ctx context.Context, e *entry, errMsg, deliveredTargets string) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	attempts := e.attempts + 1
	truncated := redact.TruncateRunes(errMsg, 300)
	if attempts >= MaxAttempts {
		execRetry(writeCtx, n.store, `
			UPDATE notification_outbox SET state = 'dead', attempts = ?, last_error = ?, delivered_targets = ?
			WHERE id = ? AND state = 'delivering'`, []any{attempts, truncated, deliveredTargets, e.id},
			func(err error) { n.log.Error("outbox dead-state write failed", "id", e.id, "err", err) })
		n.log.Error("notification went DEAD after retries", "event", e.eventType,
			"attempts", attempts, "err", truncated)
		return
	}
	next := time.Now().Add(n.backoff(attempts))
	execRetry(writeCtx, n.store, `
		UPDATE notification_outbox SET state = 'pending', attempts = ?,
		       next_attempt_at = ?, last_error = ?, delivered_targets = ?
		WHERE id = ? AND state = 'delivering'`, []any{attempts, next.Unix(), truncated, deliveredTargets, e.id},
		func(err error) { n.log.Error("outbox retry-state write failed", "id", e.id, "err", err) })
}

// deliveryLease is how long a 'delivering' claim may run before the runtime
// sweep treats it as crashed and re-queues it. Generous: a pass serially
// delivers to every receiver with a 10s client timeout each.
const deliveryLease = 15 * time.Minute

// recoverExpiredLeases re-queues 'delivering' rows whose lease expired.
// Safe under the single-instance protocol (OS advisory lock): no second
// owner can be mid-delivery on the same row.
func (n *Notifier) recoverExpiredLeases(ctx context.Context) {
	if _, err := n.store.ExecContext(ctx, `
		UPDATE notification_outbox SET state = 'pending'
		WHERE state = 'delivering' AND next_attempt_at < strftime('%s','now')`); err != nil {
		n.log.Error("outbox lease recovery failed", "err", err)
	}
}

// execRetry performs a bounded retry for a result-state write so a transient
// SQLite failure cannot strand a row in 'delivering' forever (round-1 review
// P2-02); the lease sweep is the final net.
func execRetry(ctx context.Context, db *sql.DB, query string, args []any, onFail func(error)) {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err = db.ExecContext(ctx, query, args...); err == nil {
			return
		}
		if attempt == 3 {
			break // never sleep after the final attempt
		}
		select {
		case <-ctx.Done():
			onFail(ctx.Err())
			return
		case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
		}
	}
	onFail(err)
}

func (n *Notifier) targets(ctx context.Context, eventType string) ([]WebhookTarget, error) {
	rows, err := n.store.QueryContext(ctx, `
		SELECT id, name, url, events FROM webhooks
		WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebhookTarget
	for rows.Next() {
		var t WebhookTarget
		var rawURL string
		if err := rows.Scan(&t.ID, &t.Name, &rawURL, &t.Events); err != nil {
			return nil, err
		}
		for ev := range strings.SplitSeq(t.Events, ",") {
			if strings.TrimSpace(ev) == eventType {
				dec, derr := crypto.DecryptSecretString(n.key, rawURL)
				if derr != nil {
					n.log.Error("webhook URL decryption failed; re-create webhook with current master key",
						"webhook_id", t.ID, "name", t.Name, "err", derr)
					t.decryptErr = fmt.Errorf("url decryption failed: %w", derr)
				} else {
					t.URL = dec
				}
				out = append(out, t)
				break
			}
		}
	}
	return out, rows.Err()
}

// errCategory reduces an error to its type name (never the message, which
// may embed the URL).
func errCategory(err error) string {
	s := fmt.Sprintf("%T", err)
	s = strings.TrimPrefix(s, "*")
	return strings.ReplaceAll(s, "net/url.Error", "url_error")
}

// EntryView is the API-safe outbox row.
type EntryView struct {
	ID           int64  `json:"id"`
	EventID      string `json:"eventId"`
	EventType    string `json:"eventType"`
	DatabaseName string `json:"databaseName"`
	State        string `json:"state"`
	Attempts     int    `json:"attempts"`
	LastError    string `json:"lastError,omitempty"`
	CreatedAt    int64  `json:"createdAt"`
	DeliveredAt  *int64 `json:"deliveredAt,omitempty"`
	Payload      string `json:"-"`
}

// List returns recent outbox entries, newest first.
func List(ctx context.Context, dbh *sql.DB, limit int) ([]EntryView, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := dbh.QueryContext(ctx, `
		SELECT id, event_id, event_type, database_name, state, attempts,
		       last_error, created_at, delivered_at
		FROM notification_outbox ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EntryView
	for rows.Next() {
		var e EntryView
		var delivered sql.NullInt64
		if err := rows.Scan(&e.ID, &e.EventID, &e.EventType, &e.DatabaseName,
			&e.State, &e.Attempts, &e.LastError, &e.CreatedAt, &delivered); err != nil {
			return nil, err
		}
		if delivered.Valid {
			v := delivered.Int64
			e.DeliveredAt = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Counts returns pending and dead entry counts for /metrics.
func Counts(ctx context.Context, dbh *sql.DB) (pending, dead int64, err error) {
	err = dbh.QueryRowContext(ctx, `
		SELECT
		  COALESCE(SUM(CASE WHEN state = 'pending' THEN 1 END), 0),
		  COALESCE(SUM(CASE WHEN state = 'dead' THEN 1 END), 0)
		FROM notification_outbox`).Scan(&pending, &dead)
	return
}
