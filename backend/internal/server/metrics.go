package server

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	rmetrics "runtime/metrics"
	"sort"
	"strings"
	"time"

	"github.com/web-casa/supacove/backend/internal/outbox"
)

// promLabel renders a label value in the Prometheus text format: ONLY
// backslash, double quote and newline are escaped — Go's %q additionally
// emits \t, \r, \xNN, which real Prometheus parsers reject (GLM review
// round 5: a database name containing a tab made the whole line invalid).
func promLabel(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(v) + `"`
}

func heapAllocBytes() uint64 {
	samples := []rmetrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	rmetrics.Read(samples)
	if samples[0].Value.Kind() == rmetrics.KindUint64 {
		return samples[0].Value.Uint64()
	}
	return 0
}

// handleMetrics serves the Prometheus-format /metrics endpoint.
// Authenticated by the default-deny guard. Labels are deliberately
// low-cardinality: job/verification STATUS values, database NAMES (bounded
// by the number of registrations an admin creates), never job IDs, hosts or
// object keys (dev-plan Phase 7 task 5).
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uptime := int64(time.Since(s.started).Seconds())

	var buf bytes.Buffer
	legacyName := func(name string) string {
		return "supabackup_" + strings.TrimPrefix(name, "supacove_")
	}
	emitFamily := func(name, help string, samples func(yield func(labels string, value any))) {
		l := legacyName(name)
		fmt.Fprintf(&buf, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		samples(func(labels string, value any) { fmt.Fprintf(&buf, "%s%s %v\n", name, labels, value) })
		fmt.Fprintf(&buf, "# HELP %s DEPRECATED alias of %s (legacy supabackup_ name).\n# TYPE %s gauge\n", l, name, l)
		samples(func(labels string, value any) { fmt.Fprintf(&buf, "%s%s %v\n", l, labels, value) })
	}
	gauge := func(name, help string, value any) {
		emitFamily(name, help, func(yield func(string, any)) { yield("", value) })
	}
	plain := func(name, help string, value any) {
		fmt.Fprintf(&buf, "# HELP %s %s\n# TYPE %s gauge\n%s %v\n", name, help, name, name, value)
	}
	// Collector failures are exposed explicitly: a scrape must never render
	// a query outage as a credible zero (round-1 review P2-06).
	scrapeErrors := map[string]bool{}
	markFailed := func(collector string) { scrapeErrors[collector] = true }

	gauge("supacove_uptime_seconds", "Uptime in seconds.", uptime)
	gauge("supacove_go_goroutines", "Number of goroutines.", runtime.NumGoroutine())
	gauge("supacove_heap_alloc_bytes", "Heap allocation in bytes.", heapAllocBytes())

	// Job outcomes (Phase 7: 任务数 per status).
	rows, err := s.store.DB.QueryContext(ctx, `SELECT status, COUNT(*) FROM jobs GROUP BY status`)
	if err != nil {
		markFailed("jobs")
	} else {
		type kv struct {
			status string
			n      int64
		}
		var kvs []kv
		ok := true
		for rows.Next() {
			var x kv
			if err := rows.Scan(&x.status, &x.n); err != nil {
				markFailed("jobs")
				ok = false
				break
			}
			kvs = append(kvs, x)
		}
		if rows.Err() != nil {
			markFailed("jobs")
			ok = false
		}
		rows.Close() //nolint:sqlclosecheck // rows fully scanned then closed before emitting
		if ok {
			var succeededCount, failedCount int64
			for _, x := range kvs {
				switch x.status {
				case "succeeded":
					succeededCount = x.n
				case "failed":
					failedCount = x.n
				}
			}
			emitFamily("supacove_jobs", "Backup jobs by terminal/active status (current state distribution, NOT a monotonic counter).",
				func(yield func(string, any)) {
					for _, x := range kvs {
						yield(fmt.Sprintf("{status=%s}", promLabel(x.status)), x.n)
					}
				})
			plain("supabackup_jobs_succeeded", "DEPRECATED alias of supacove_jobs{status=\"succeeded\"}.", succeededCount)
			plain("supabackup_jobs_failed", "DEPRECATED alias of supacove_jobs{status=\"failed\"}.", failedCount)
		}
	}

	// Remote commit inputs (protocol C success rate).
	var committed, uploadFailed int64
	if err := s.store.DB.QueryRowContext(ctx,
		`SELECT
		   COALESCE(SUM(CASE WHEN remote_state IN ('committed','deleted') THEN 1 END), 0),
		   COALESCE(SUM(CASE WHEN status = 'failed' AND error_class = 'storage_upload' THEN 1 END), 0)
		 FROM jobs`).Scan(&committed, &uploadFailed); err != nil {
		markFailed("remote")
	} else {
		gauge("supacove_remote_commits", "Backups remotely committed (or deleted after a committed lifetime).", committed)
		gauge("supacove_remote_upload_failures", "Jobs failed in the storage_upload class.", uploadFailed)
	}

	// Verification status distribution over succeeded backups.
	vrows, err := s.store.DB.QueryContext(ctx, `
		SELECT COALESCE(NULLIF(verify_status,''),'none'), COUNT(*)
		FROM jobs WHERE status = 'succeeded' GROUP BY 1`)
	if err != nil {
		markFailed("verification")
	} else {
		type kv struct {
			status string
			n      int64
		}
		var kvs []kv
		ok := true
		for vrows.Next() {
			var x kv
			if err := vrows.Scan(&x.status, &x.n); err != nil {
				markFailed("verification")
				ok = false
				break
			}
			kvs = append(kvs, x)
		}
		if vrows.Err() != nil {
			markFailed("verification")
			ok = false
		}
		vrows.Close() //nolint:sqlclosecheck // rows fully scanned then closed before emitting
		if ok {
			emitFamily("supacove_verification", "Restore-verification states of succeeded backups.",
				func(yield func(string, any)) {
					for _, x := range kvs {
						yield(fmt.Sprintf("{status=%s}", promLabel(x.status)), x.n)
					}
				})
		}
	}

	// Last successful snapshot per database (what the dead-man switch
	// watches; snapshot instant, not completion).
	lrows, err := s.store.DB.QueryContext(ctx, `
		SELECT d.name, MAX(j.started_at) FROM databases d
		JOIN jobs j ON j.database_id = d.id AND j.status = 'succeeded' AND j.started_at IS NOT NULL
		WHERE d.deleted_at IS NULL
		GROUP BY d.id, d.name`)
	if err != nil {
		markFailed("last_success")
	} else {
		type kv struct {
			name string
			at   int64
		}
		var kvs []kv
		ok := true
		for lrows.Next() {
			var name string
			var at sql.NullInt64
			if err := lrows.Scan(&name, &at); err != nil {
				markFailed("last_success")
				ok = false
				break
			}
			if at.Valid {
				kvs = append(kvs, kv{name: name, at: at.Int64})
			}
		}
		if lrows.Err() != nil {
			markFailed("last_success")
			ok = false
		}
		lrows.Close() //nolint:sqlclosecheck // rows fully scanned then closed before emitting
		if ok {
			emitFamily("supacove_last_success_timestamp", "Last successful backup snapshot per database (unix seconds).",
				func(yield func(string, any)) {
					for _, x := range kvs {
						yield(fmt.Sprintf("{database=%s}", promLabel(x.name)), x.at)
					}
				})
		}
	}

	// Staging disk usage (bounded by retention; omit on walk error rather than emitting fake 0).
	stagingBytes, stagingErr := s.stagingBytes()
	if stagingErr {
		markFailed("staging")
	} else {
		gauge("supacove_staging_bytes", "Bytes currently staged in the local staging directory.", stagingBytes)
	}

	// Notification outbox health.
	pending, dead, err := outbox.Counts(ctx, s.store.DB)
	if err != nil {
		markFailed("outbox")
	} else {
		gauge("supacove_outbox_pending", "Notification outbox entries awaiting delivery.", pending)
		gauge("supacove_outbox_dead", "Notification outbox entries that exhausted retries.", dead)
	}

	// Overview protection states (Phase 7 four-state view).
	orows, err := s.store.DB.QueryContext(ctx, `
		SELECT d.max_age_hours,
		       (SELECT j.started_at FROM jobs j WHERE j.database_id = d.id AND j.status = 'succeeded' ORDER BY j.id DESC LIMIT 1)
		FROM databases d WHERE d.deleted_at IS NULL`)
	if err != nil {
		markFailed("protection")
	} else {
		counts := map[string]int64{}
		now := time.Now()
		ok := true
		for orows.Next() {
			var maxAge int64
			var started *int64
			if err := orows.Scan(&maxAge, &started); err != nil {
				markFailed("protection")
				ok = false
				break
			}
			state := "never"
			if started != nil && *started > 0 {
				if maxAge > 0 && now.Sub(time.Unix(*started, 0)) > time.Duration(maxAge)*time.Hour {
					state = "expired"
				} else {
					state = "fresh"
				}
			}
			counts[state]++
		}
		if orows.Err() != nil {
			markFailed("protection")
			ok = false
		}
		orows.Close() //nolint:sqlclosecheck // rows fully scanned then closed before emitting
		if ok {
			emitFamily("supacove_databases_protection", "Databases by protection state (fresh/expired/never).",
				func(yield func(string, any)) {
					for _, state := range []string{"fresh", "expired", "never"} {
						yield(fmt.Sprintf("{state=%s}", promLabel(state)), counts[state])
					}
				})
		}
	}

	// Surface collector failures explicitly (omit the metric when clean so
	// alerting on its absence/positive value is trivial).
	if len(scrapeErrors) > 0 {
		names := make([]string, 0, len(scrapeErrors))
		for c := range scrapeErrors {
			names = append(names, c)
		}
		sort.Strings(names)
		emitFamily("supacove_scrape_errors", "Collectors that failed during this scrape.",
			func(yield func(string, any)) {
				for _, c := range names {
					yield(fmt.Sprintf("{collector=%s}", promLabel(c)), 1)
				}
			})
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = w.Write(buf.Bytes())
}

// stagingBytes walks the staging directory summing regular file sizes.
// Transient ENOENT errors caused by concurrent backup temp-file renames or
// credential-dir cleanups are ignored instead of causing false scrape_errors.
func (s *Server) stagingBytes() (int64, bool) {
	if s.stagingDir == "" {
		return 0, false
	}
	if _, err := os.Stat(s.stagingDir); err != nil {
		return 0, true
	}
	var total int64
	var stagingWalkFailed bool
	err := filepath.WalkDir(s.stagingDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path != s.stagingDir && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			stagingWalkFailed = true
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		} else if !errors.Is(err, os.ErrNotExist) {
			stagingWalkFailed = true
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		stagingWalkFailed = true
	}
	return total, stagingWalkFailed
}
