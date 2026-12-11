package verifier

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type preloadSpec struct {
	library   string
	extraGUCs []string
}

// preloadAllowlist maps PostgreSQL extension names requiring
// shared_preload_libraries to their shared library name and safe companion
// GUCs for throwaway verification instances.
//
// Security invariant (Pi Review P0-2): pg_cron MUST disable job execution
// (`cron.launch_active_jobs=off`, `cron.max_running_jobs=0`) so restored
// `cron.job` rows from an untrusted backup can NEVER execute inside the
// throwaway verification instance.
var preloadAllowlist = map[string]preloadSpec{
	"pg_stat_statements": {
		library:   "pg_stat_statements",
		extraGUCs: []string{"pg_stat_statements.track=none"},
	},
	"pgaudit": {
		library:   "pgaudit",
		extraGUCs: []string{"pgaudit.log=none"},
	},
	"pg_cron": {
		library: "pg_cron",
		extraGUCs: []string{
			"cron.database_name=postgres",
			"cron.launch_active_jobs=off",
			"cron.max_running_jobs=0",
		},
	},
	"auto_explain": {
		library: "auto_explain",
	},
}

// resolvePreloadOptions inspects the union of manifest & TOC extension names,
// checks which allowlisted shared libraries actually exist in pgBin's libdir,
// and returns the deterministic library list plus `-c key=val` flags for pg_ctl.
func resolvePreloadOptions(ctx context.Context, pgBin string, env []string, extensions []string) (libs []string, gucFlags []string) {
	if len(extensions) == 0 {
		return nil, nil
	}
	pkgLibDir := detectPkgLibDir(ctx, pgBin, env)
	if pkgLibDir == "" {
		return nil, nil
	}
	seenLib := make(map[string]struct{})
	seenGUC := make(map[string]struct{})
	for _, raw := range extensions {
		ext := strings.ToLower(strings.TrimSpace(raw))
		spec, ok := preloadAllowlist[ext]
		if !ok {
			continue
		}
		if _, dup := seenLib[spec.library]; dup {
			continue
		}
		soPath := filepath.Join(pkgLibDir, spec.library+".so")
		if st, err := os.Stat(soPath); err != nil || !st.Mode().IsRegular() {
			continue
		}
		seenLib[spec.library] = struct{}{}
		libs = append(libs, spec.library)
		for _, g := range spec.extraGUCs {
			if _, gdup := seenGUC[g]; !gdup {
				seenGUC[g] = struct{}{}
				gucFlags = append(gucFlags, g)
			}
		}
	}
	sort.Strings(libs)
	sort.Strings(gucFlags)
	return libs, gucFlags
}

func detectPkgLibDir(ctx context.Context, pgBin string, env []string) string {
	// 1) Try sibling pg_config --pkglibdir when installed.
	pgConfig := filepath.Join(pgBin, "pg_config")
	if st, err := os.Stat(pgConfig); err == nil && !st.IsDir() {
		pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(pCtx, pgConfig, "--pkglibdir")
		cmd.Env = env
		if out, err := cmd.Output(); err == nil {
			dir := strings.TrimSpace(string(out))
			if dir != "" {
				if dst, serr := os.Stat(dir); serr == nil && dst.IsDir() {
					return dir
				}
			}
		}
	}
	// 2) Standard Debian/PGDG layout: /usr/lib/postgresql/<maj>/bin -> ../lib
	cand := filepath.Join(filepath.Dir(pgBin), "lib")
	if st, err := os.Stat(cand); err == nil && st.IsDir() {
		return cand
	}
	return ""
}

// EmbeddedAvailableExtensions performs a zero-initdb scan of the embedded PG
// installation's extension `.control` files (e.g. /usr/share/postgresql/19/extension)
// so `auto` verification mode can route to an external verifier BEFORE burning
// initdb/startup cost when a required extension (postgis, timescaledb, etc.) is
// absent (Pi Review P1-7). Returns nil if the extension share directory cannot
// be determined (e.g. stub test binaries).
func EmbeddedAvailableExtensions(pgBin string) map[string]bool {
	// Standard Debian/PGDG layout: /usr/lib/postgresql/<maj>/bin -> /usr/share/postgresql/<maj>/extension
	cleanBin := filepath.Clean(pgBin)
	parts := strings.Split(cleanBin, string(filepath.Separator))
	var shareExtDir string
	for i := len(parts) - 1; i >= 2; i-- {
		if parts[i] == "bin" && parts[i-2] == "postgresql" {
			maj := parts[i-1]
			cand := filepath.Join("/usr/share/postgresql", maj, "extension")
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				shareExtDir = cand
				break
			}
		}
	}
	if shareExtDir == "" {
		cand := filepath.Join(filepath.Dir(cleanBin), "share", "extension")
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			shareExtDir = cand
		}
	}
	if shareExtDir == "" {
		return nil
	}
	entries, err := os.ReadDir(shareExtDir)
	if err != nil {
		return nil
	}
	avail := make(map[string]bool, len(entries))
	// plpgsql is built into PostgreSQL core (control may live in share/extension too).
	avail["plpgsql"] = true
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".control") {
			avail[strings.TrimSuffix(name, ".control")] = true
		}
	}
	return avail
}
