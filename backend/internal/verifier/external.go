package verifier

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/web-casa/supacove/backend/internal/pgclient"
)

// ExternalTarget describes an external PostgreSQL server used to host
// throwaway verification databases (`sb_verify_<inst8>_<job>_<ts>_<rand6>`).
type ExternalTarget struct {
	Name          string
	Conn          *pgclient.ConnInfo
	AllowSameHost bool
	InstanceID    string // 8-hex-char persistent SupaCove instance ID
	// ClientBinOverride optionally overrides /usr/lib/postgresql/*/bin lookup (tests).
	ClientBinOverride string
	// ResolveHost optionally overrides DNS resolution (tests).
	ResolveHost func(ctx context.Context, host string) ([]net.IP, error)
}

// ExtAvailability describes one available extension on an external PG server.
type ExtAvailability struct {
	DefaultVersion string
	Trusted        bool
	Versions       map[string]bool
}

// ExternalProbeResult captures live server capabilities from ProbeExternalTarget.
type ExternalProbeResult struct {
	ServerVersion     string
	ServerMajor       int
	ServerVersionNum  int
	IsSuperuser       bool
	CanCreateDB       bool
	Extensions        map[string]ExtAvailability
	AvailableExtNames []string
}

var (
	// Strict regexes for instance-scoped external temp DBs & ephemeral roles (Pi Review P1-4, P2-1).
	externalTempDBRe        = regexp.MustCompile(`^sb_verify_([0-9a-f]{8})_([0-9]+)_([0-9]+)_([0-9a-f]{6})$`)
	externalEphemeralRoleRe = regexp.MustCompile(`^sbv_([0-9a-f]{8})_([0-9]+)_([0-9a-f]{6})_[or]$`)
	instanceIDHexRe         = regexp.MustCompile(`^[0-9a-f]{8}$`)
	pgClientMajorRe         = regexp.MustCompile(`pg_restore \(PostgreSQL\) (\d+)`)
)

// ValidateExternalWritableSessionAttrs refuses read-only/standby/prefer-standby
// session attributes on external verification targets because verification must
// run CREATE DATABASE and pg_restore (Pi Review P1-13).
func ValidateExternalWritableSessionAttrs(ci *pgclient.ConnInfo) error {
	if ci == nil {
		return nil
	}
	switch ci.TargetSessionAttrs {
	case "", "any", "read-write", "primary":
		return nil
	default:
		return fmt.Errorf("external verification target must be writable; target_session_attrs=%q is not allowed (use any, read-write, or primary)", ci.TargetSessionAttrs)
	}
}

// ProbeExternalTarget connects to an external verification PostgreSQL instance
// (via netguard + optional SB_PG_SSLROOTCERT), verifies PG >= 13 and CREATEDB
// privileges, and collects available extensions with their trusted flags and
// installable versions (Pi Review P1-1, P1-3, P1-6, P2-2).
func ProbeExternalTarget(ctx context.Context, ci *pgclient.ConnInfo) (*ExternalProbeResult, error) {
	return probeExternalTargetPinned(ctx, ci, nil)
}

func probeExternalTargetPinned(ctx context.Context, ci *pgclient.ConnInfo, pinnedByHost map[string][]string) (*ExternalProbeResult, error) {
	if err := ValidateExternalWritableSessionAttrs(ci); err != nil {
		return nil, err
	}
	pCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	conn, err := pgclient.ConnectPinnedByHost(pCtx, ci, pinnedByHost)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(pCtx)) }()

	res := &ExternalProbeResult{
		Extensions: make(map[string]ExtAvailability),
	}
	if err := conn.QueryRow(pCtx, `SELECT version(), current_setting('server_version_num')::int`).
		Scan(&res.ServerVersion, &res.ServerVersionNum); err != nil {
		return nil, fmt.Errorf("probe version: %w", err)
	}
	res.ServerMajor = res.ServerVersionNum / 10000
	if res.ServerVersionNum < 130000 {
		return nil, fmt.Errorf("external verification requires PostgreSQL >= 13 (for DROP DATABASE WITH FORCE); server is %s", res.ServerVersion)
	}

	if err := conn.QueryRow(pCtx, `SELECT rolcreatedb, rolsuper FROM pg_roles WHERE rolname = current_user`).
		Scan(&res.CanCreateDB, &res.IsSuperuser); err != nil {
		return nil, fmt.Errorf("probe role privileges: %w", err)
	}
	if !res.CanCreateDB && !res.IsSuperuser {
		return nil, fmt.Errorf("role %q lacks CREATEDB privilege required to create throwaway verification databases", ci.User)
	}

	rows, err := conn.Query(pCtx, `
		SELECT e.name,
		       COALESCE(e.default_version, ''),
		       COALESCE(v.version, ''),
		       COALESCE(v.trusted, false)
		FROM pg_available_extensions e
		LEFT JOIN pg_available_extension_versions v ON v.name = e.name
		ORDER BY e.name, v.version`)
	if err != nil {
		return nil, fmt.Errorf("probe available extensions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, defVer, ver string
		var trusted bool
		if err := rows.Scan(&name, &defVer, &ver, &trusted); err != nil {
			return nil, err
		}
		ea, ok := res.Extensions[name]
		if !ok {
			ea = ExtAvailability{
				DefaultVersion: defVer,
				Versions:       make(map[string]bool),
			}
		}
		if ver != "" {
			ea.Versions[ver] = true
			if ver == defVer {
				ea.Trusted = trusted
			}
		}
		res.Extensions[name] = ea
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.AvailableExtNames = make([]string, 0, len(res.Extensions))
	for name := range res.Extensions {
		res.AvailableExtNames = append(res.AvailableExtNames, name)
	}
	sort.Strings(res.AvailableExtNames)
	return res, nil
}

// CheckSameHostConflict refuses pointing an external verifier at the same
// (host, port) or resolved IP:port as ANY endpoint of ANY active managed
// database (full Cartesian check across HA multi-host lists; Pi Review P1-5, P1-13).
func CheckSameHostConflict(ctx context.Context, target *pgclient.ConnInfo, managed []*pgclient.ConnInfo, resolveFn func(context.Context, string) ([]net.IP, error)) error {
	if target == nil || len(managed) == 0 {
		return nil
	}
	tEps := target.AllHosts()
	pinnedByHost := make(map[string][]string, len(tEps))
	for _, ep := range tEps {
		key := strings.ToLower(strings.TrimSpace(ep.Host))
		if _, done := pinnedByHost[key]; done {
			continue
		}
		ips, err := resolveIPSlice(ctx, ep.Host, resolveFn)
		if err != nil {
			return fmt.Errorf("cannot verify external target %s:%s is distinct from managed databases (DNS resolution failed): %w", ep.Host, effectivePort(ep.Port), err)
		}
		pinnedByHost[key] = ips
	}
	return checkSameHostConflictByHost(ctx, target, pinnedByHost, managed, resolveFn)
}

func checkSameHostConflictByHost(ctx context.Context, target *pgclient.ConnInfo, pinnedByHost map[string][]string, managed []*pgclient.ConnInfo, resolveFn func(context.Context, string) ([]net.IP, error)) error {
	if target == nil || len(managed) == 0 {
		return nil
	}
	tEps := target.AllHosts()
	managedIPCache := make(map[string]map[string]struct{})
	for _, m := range managed {
		if m == nil {
			continue
		}
		for _, mEp := range m.AllHosts() {
			mPort := effectivePort(mEp.Port)
			mHost := strings.ToLower(strings.TrimSpace(mEp.Host))
			for _, tEp := range tEps {
				tPort := effectivePort(tEp.Port)
				if mPort != tPort {
					continue
				}
				tHost := strings.ToLower(strings.TrimSpace(tEp.Host))
				if mHost == tHost {
					return fmt.Errorf("external verification target %s:%s matches a managed database host; use a dedicated server or explicitly enable allowSameHost", tEp.Host, tPort)
				}
				tIPs := pinnedByHost[tHost]
				if len(tIPs) > 0 {
					mIPs, cached := managedIPCache[mHost]
					if !cached {
						var mErr error
						mIPs, mErr = resolveIPSet(ctx, mEp.Host, resolveFn)
						if mErr != nil {
							return fmt.Errorf("cannot confirm external target %s:%s is distinct from managed host %s (DNS resolution failed): %w", tEp.Host, tPort, mEp.Host, mErr)
						}
						managedIPCache[mHost] = mIPs
					}
					for _, ip := range tIPs {
						if _, overlap := mIPs[ip]; overlap {
							return fmt.Errorf("external verification target %s:%s resolves to the same IP (%s) as a managed database; use a dedicated server or explicitly enable allowSameHost", tEp.Host, tPort, ip)
						}
					}
				}
			}
		}
	}
	return nil
}

func resolveIPSlice(ctx context.Context, host string, resolveFn func(context.Context, string) ([]net.IP, error)) ([]string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, fmt.Errorf("empty host")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return []string{addr.Unmap().String()}, nil
	}
	return pgclient.ResolvePinned(ctx, host, resolveFn)
}

func effectivePort(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "5432"
	}
	return p
}

func resolveIPSet(ctx context.Context, host string, resolveFn func(context.Context, string) ([]net.IP, error)) (map[string]struct{}, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, fmt.Errorf("empty host")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return map[string]struct{}{addr.Unmap().String(): {}}, nil
	}
	ips, err := pgclient.ResolvePinned(ctx, host, resolveFn)
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(ips))
	for _, ip := range ips {
		out[ip] = struct{}{}
	}
	return out, nil
}

// FindClientBinForMajor selects a PostgreSQL client directory (containing both
// pg_restore and psql) strictly from fixed /usr/lib/postgresql/*/bin paths
// (never untrusted PATH — Pi Review P2-3) unless overrideDir is set.
// Prefers exact major == targetMajor (when >= minRestoreMajor) so PG 17+
// pg_restore does not emit `SET transaction_timeout` against PG <= 16 targets.
func FindClientBinForMajor(targetMajor, minRestoreMajor int, overrideDir string) (string, int, error) {
	if overrideDir != "" {
		maj, err := probePGRestoreMajor(overrideDir)
		if err != nil {
			return "", 0, err
		}
		return overrideDir, maj, nil
	}
	floor := max(minRestoreMajor, 14)
	dirs, _ := filepath.Glob("/usr/lib/postgresql/*/bin")
	bestDir, bestMajor := "", -1
	exactDir := ""
	for _, dir := range dirs {
		if _, err := os.Stat(filepath.Join(dir, "psql")); err != nil {
			continue
		}
		maj, err := probePGRestoreMajor(dir)
		if err != nil || maj < floor {
			continue
		}
		if targetMajor > 0 && maj == targetMajor {
			exactDir = dir
		}
		if maj >= targetMajor && (bestDir == "" || maj < bestMajor) {
			bestDir, bestMajor = dir, maj
		}
	}
	if exactDir != "" {
		return exactDir, targetMajor, nil
	}
	if bestDir != "" {
		return bestDir, bestMajor, nil
	}
	return "", 0, fmt.Errorf("no PostgreSQL client binaries in /usr/lib/postgresql/*/bin satisfy target major %d (min restore %d)", targetMajor, floor)
}

func probePGRestoreMajor(dir string) (int, error) {
	bin := filepath.Join(dir, "pg_restore")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return 0, err
	}
	m := pgClientMajorRe.FindStringSubmatch(string(out))
	if m == nil {
		return 0, fmt.Errorf("unrecognized pg_restore version output in %s", dir)
	}
	return strconv.Atoi(m[1])
}

// SweepExternalResiduals removes orphaned temp databases (`sb_verify_<inst8>_*`)
// and ephemeral roles (`sbv_<inst8>_*`) belonging exclusively to THIS SupaCove
// instance that are older than maxAge and have zero active connections
// (Pi Review P0-1, P1-4).
func SweepExternalResiduals(ctx context.Context, ci *pgclient.ConnInfo, instanceID string, maxAge time.Duration) (droppedDBs int, err error) {
	if !instanceIDHexRe.MatchString(instanceID) || ci == nil {
		return 0, nil
	}
	if maxAge < time.Hour {
		maxAge = time.Hour
	}
	sCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	conn, err := pgclient.Connect(sCtx, ci)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(sCtx)) }()

	var verNum int
	var isSuper bool
	if err := conn.QueryRow(sCtx, `SELECT current_setting('server_version_num')::int, rolsuper FROM pg_roles WHERE rolname = current_user`).
		Scan(&verNum, &isSuper); err != nil {
		return 0, err
	}
	if verNum < 130000 {
		return 0, nil
	}

	prefix := `sb\_verify\_` + instanceID + `\_%`
	rows, err := conn.Query(sCtx, `
		SELECT d.datname
		FROM pg_database d
		JOIN pg_roles r ON r.oid = d.datdba
		WHERE d.datname LIKE $1 ESCAPE '\'
		  AND (r.rolname = current_user OR $2)
		  AND NOT EXISTS (
		      SELECT 1 FROM pg_stat_activity a WHERE a.datname = d.datname
		  )`, prefix, isSuper)
	if err != nil {
		return 0, err
	}
	var candidates []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			candidates = append(candidates, name)
		}
	}
	rows.Close()

	now := time.Now().Unix()
	var errs []error
	for _, dbName := range candidates {
		m := externalTempDBRe.FindStringSubmatch(dbName)
		if m == nil || m[1] != instanceID {
			continue
		}
		ts, perr := strconv.ParseInt(m[3], 10, 64)
		if perr != nil || time.Duration(now-ts)*time.Second < maxAge {
			continue
		}
		// Drop WITHOUT WITH (FORCE) so PostgreSQL atomically refuses if a live
		// session connected between pg_stat_activity and DROP (Codex P1-4).
		dropSQL := fmt.Sprintf("DROP DATABASE IF EXISTS %s", quotePGIdent(dbName))
		if _, derr := conn.Exec(sCtx, dropSQL); derr != nil {
			errs = append(errs, fmt.Errorf("drop orphan %s: %w", dbName, derr))
			continue
		}
		droppedDBs++
	}

	// Sweep orphaned ephemeral roles belonging strictly to this instance when
	// connected as superuser (roles are only created for superuser external runs).
	if isSuper {
		rolePrefix := `sbv\_` + instanceID + `\_%`
		rRows, rerr := conn.Query(sCtx, `
			SELECT r.rolname
			FROM pg_roles r
			WHERE r.rolname LIKE $1 ESCAPE '\'
			  AND NOT r.rolsuper
			  AND NOT r.rolcanlogin
			  AND NOT EXISTS (
			      SELECT 1 FROM pg_shdepend sd
			      WHERE sd.refclassid = 'pg_authid'::regclass AND sd.refobjid = r.oid
			  )`, rolePrefix)
		if rerr == nil {
			var orphanRoles []string
			for rRows.Next() {
				var rn string
				if err := rRows.Scan(&rn); err == nil {
					if m := externalEphemeralRoleRe.FindStringSubmatch(rn); m != nil && m[1] == instanceID {
						orphanRoles = append(orphanRoles, rn)
					}
				}
			}
			rRows.Close()
			for _, rn := range orphanRoles {
				_, _ = conn.Exec(sCtx, "DROP ROLE IF EXISTS "+quotePGIdent(rn))
			}
		}
	}
	return droppedDBs, errors.Join(errs...)
}

// externalEnv builds the strict subprocess environment for external psql and
// pg_restore calls (Pi Review P1-2 & P1-8): explicitly passes PGPASSFILE,
// PGCONNECT_TIMEOUT, and optional PGSSLROOTCERT without inheriting any host PG* vars.
func externalEnv(home, passFile, sslMode string) []string {
	env := minimalEnv(home)
	env = append(env,
		"PGPASSFILE="+passFile,
		"PGCONNECT_TIMEOUT=15",
	)
	if ca := pgclient.RootCAFile(); ca != "" && pgclient.NeedsRootCA(sslMode) {
		env = append(env, "PGSSLROOTCERT="+ca)
	}
	return env
}

func libpqPassField(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `:`, `\:`)
	return s
}

func runExternalOutput(ctx context.Context, clientBin string, env []string, name string, args ...string) (string, error) {
	return runExternalOutputCap(ctx, clientBin, env, 256*1024, false, name, args...)
}

func runExternalOutputStrict(ctx context.Context, clientBin string, env []string, maxBytes int, name string, args ...string) (string, error) {
	return runExternalOutputCap(ctx, clientBin, env, maxBytes, true, name, args...)
}

func runExternalOutputCap(ctx context.Context, clientBin string, env []string, maxBytes int, failOnTruncate bool, name string, args ...string) (string, error) {
	full := filepath.Join(clientBin, name)
	cmd := exec.CommandContext(ctx, full, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	outBuf := newBoundedBuffer(maxBytes)
	errBuf := newBoundedBuffer(64 * 1024)
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(errBuf.String())
		if detail == "" {
			detail = strings.TrimSpace(outBuf.String())
		}
		return "", fmt.Errorf("%s: %w: %s", name, err, detail)
	}
	if failOnTruncate && outBuf.truncated {
		return "", fmt.Errorf("%s: %w (%d bytes)", name, errOutputTruncated, maxBytes)
	}
	return strings.TrimSpace(outBuf.String()), nil
}

// verifyExternalWithPlaintext runs full deep verification against an external
// PostgreSQL server using an ALREADY-DECRYPTED plaintext dump and parsed TOC
// (Pi Review P1-7 zero double-decryption, P0-1 ephemeral NOLOGIN roles scoped
// strictly to tempDB, P1-6 TimescaleDB pre/post_restore hooks).
func (v *Verifier) verifyExternalWithPlaintext(
	ctx context.Context,
	start time.Time,
	input Input,
	workDir string,
	plainPath string,
	parsedTOC *ParsedTOC,
	tocRaw string,
	target ExternalTarget,
) (res Result) {
	fail := func(status Status, profile, format string, args ...any) Result {
		msg := fmt.Sprintf(format, args...)
		return Result{
			Status:       status,
			Detail:       msg,
			ErrorMessage: msg,
			Duration:     time.Since(start),
			Profile:      profile,
		}
	}

	targetLabel := strings.TrimSpace(target.Name)
	if targetLabel == "" {
		targetLabel = "external"
	}
	if target.Conn == nil {
		return fail(StatusFailed, "external:unknown ("+targetLabel+")", "external verification target connection is nil")
	}

	// 1) Resolve every host in target.Conn.AllHosts() ONCE and pin the exact
	// validated IPs per host across anti-self-target conflict check, live probe,
	// maintenance connection, and every libpq subprocess (Codex P1-2, Pi P1-2/P1-13).
	if err := ValidateExternalWritableSessionAttrs(target.Conn); err != nil {
		return fail(StatusUnsupported, "external:blocked ("+targetLabel+")", "%v", err)
	}
	tEps := target.Conn.AllHosts()
	pinnedByHost := make(map[string][]string, len(tEps))
	perHostIPs := make([][]string, len(tEps))
	for i, ep := range tEps {
		ips, rerr := resolveIPSlice(ctx, ep.Host, target.ResolveHost)
		if rerr != nil {
			return fail(StatusFailed, "external:unreachable ("+targetLabel+")", "external target DNS/netguard check (%s): %v", ep.Host, rerr)
		}
		pinnedByHost[strings.ToLower(strings.TrimSpace(ep.Host))] = ips
		perHostIPs[i] = ips
	}
	if !target.AllowSameHost {
		if err := checkSameHostConflictByHost(ctx, target.Conn, pinnedByHost, input.ManagedConns, target.ResolveHost); err != nil {
			return fail(StatusUnsupported, "external:blocked ("+targetLabel+")", "%v", err)
		}
	}

	// 2) Live probe right before verification over the exact pinned IPs (Pi P2-2, Codex P1-2).
	probe, err := probeExternalTargetPinned(ctx, target.Conn, pinnedByHost)
	if err != nil {
		return fail(StatusFailed, "external:unreachable ("+targetLabel+")", "external verifier probe: %v", err)
	}
	profile := fmt.Sprintf("external:%d (%s)", probe.ServerMajor, targetLabel)

	// 2b) Non-superuser external targets cannot provision ephemeral NOLOGIN
	// isolation roles; refuse executing custom SQL checks directly as the
	// CREATEDB login role (Codex Review P1-3).
	if !probe.IsSuperuser && len(input.SQLChecks) > 0 {
		return fail(StatusUnsupported, profile,
			"custom SQL verification assertions on external target %s require a superuser role so SupaCove can isolate restored objects under ephemeral NOLOGIN roles; use a superuser external target or remove SQL assertions",
			targetLabel)
	}

	// 3) Major-version & PG 19 scs=off compatibility gates.
	reqMajor := max(input.SourceMajor, input.MinRestoreMajor)
	if reqMajor > 0 && reqMajor > probe.ServerMajor {
		return fail(StatusUnsupported, profile,
			"external PG %d (%s) cannot verify archive requiring PostgreSQL >= %d",
			probe.ServerMajor, targetLabel, reqMajor)
	}
	if probe.ServerMajor >= 19 && strings.EqualFold(strings.TrimSpace(input.StandardConformingStrings), "off") &&
		input.ClientMajor > 0 && input.ClientMajor < 19 {
		return fail(StatusUnsupported, profile,
			"external PG %d (%s) permanently enforces standard_conforming_strings=on and cannot safely verify an archive dumped by pg_dump %d from a server with standard_conforming_strings=off",
			probe.ServerMajor, targetLabel, input.ClientMajor)
	}

	// 4) Union of manifest + TOC extensions & installability check (Pi P1-1, P1-6, P1-7).
	allExts := unionExtensions(input.ExpectedExtensions, parsedTOC)
	hasTimescale := false
	var missingExts, untrustedExts []string
	for _, ext := range allExts {
		if ext == "timescaledb" {
			hasTimescale = true
		}
		ea, ok := probe.Extensions[ext]
		if !ok {
			missingExts = append(missingExts, ext)
			continue
		}
		if !probe.IsSuperuser && !ea.Trusted {
			untrustedExts = append(untrustedExts, ext)
		}
	}
	if len(missingExts) > 0 {
		return fail(StatusUnsupported, profile,
			"external PG %d (%s) cannot provide required extensions: %s",
			probe.ServerMajor, targetLabel, strings.Join(missingExts, ", "))
	}
	if len(untrustedExts) > 0 {
		return fail(StatusUnsupported, profile,
			"external verifier role %q on %s is not a superuser and cannot install untrusted extension(s): %s",
			target.Conn.User, targetLabel, strings.Join(untrustedExts, ", "))
	}

	// TimescaleDB version & superuser gate (Pi P1-6).
	timescaleSrcVer := ""
	if hasTimescale {
		if !probe.IsSuperuser {
			return fail(StatusUnsupported, profile,
				"TimescaleDB restore verification requires a superuser role on external target %s (for timescaledb_pre_restore/post_restore)", targetLabel)
		}
		if vStr := strings.TrimSpace(input.ExpectedExtensionVersions["timescaledb"]); vStr != "" {
			ea := probe.Extensions["timescaledb"]
			if !ea.Versions[vStr] && ea.DefaultVersion != vStr {
				return fail(StatusUnsupported, profile,
					"TimescaleDB version mismatch: archive requires timescaledb %s, external target %s offers default %s",
					vStr, targetLabel, ea.DefaultVersion)
			}
			timescaleSrcVer = vStr
		}
	}

	// 5) Pick version-matched client binaries from fixed /usr/lib/postgresql/*/bin (Pi P2-3).
	clientBin, _, err := FindClientBinForMajor(probe.ServerMajor, input.MinRestoreMajor, target.ClientBinOverride)
	if err != nil {
		return fail(StatusUnsupported, profile, "external client selection: %v", err)
	}

	// 6) Prepare restricted 0700/0600 PGPASSFILE with dbname='*' (Pi P1-2).
	passDir, err := os.MkdirTemp(workDir, "ext-creds-")
	if err != nil {
		return fail(StatusFailed, profile, "create external passfile dir: %v", err)
	}
	passFile := filepath.Join(passDir, "pgpass")
	var passLines strings.Builder
	for _, ep := range tEps {
		fmt.Fprintf(&passLines, "%s:%s:*:%s:%s\n",
			libpqPassField(ep.Host),
			libpqPassField(effectivePort(ep.Port)),
			libpqPassField(target.Conn.User),
			libpqPassField(target.Conn.Password))
	}
	if err := os.WriteFile(passFile, []byte(passLines.String()), 0o600); err != nil {
		_ = os.RemoveAll(passDir)
		return fail(StatusFailed, profile, "write external passfile: %v", err)
	}
	env := externalEnv(workDir, passFile, target.Conn.SSLMode)

	// 7) Generate instance-scoped unique temp DB name & ephemeral NOLOGIN role names (Pi P0-1, P1-4, P2-2).
	instID := strings.TrimSpace(target.InstanceID)
	if !instanceIDHexRe.MatchString(instID) {
		_ = os.RemoveAll(passDir)
		return fail(StatusFailed, profile, "invalid or missing 8-hex instance ID for external verification")
	}
	var rnd [3]byte
	_, _ = rand.Read(rnd[:])
	randHex := hex.EncodeToString(rnd[:])
	tempDB := fmt.Sprintf("sb_verify_%s_%d_%d_%s", instID, input.JobID, time.Now().Unix(), randHex)
	ephemeralOwner := fmt.Sprintf("sbv_%s_%d_%s_o", instID, input.JobID, randHex)
	ephemeralReader := fmt.Sprintf("sbv_%s_%d_%s_r", instID, input.JobID, randHex)

	// Connect to maintenance DB over the exact same pinned IPs (Codex P1-2, Pi P1-2).
	maintConn, err := pgclient.ConnectPinnedByHost(ctx, target.Conn, pinnedByHost)
	if err != nil {
		_ = os.RemoveAll(passDir)
		return fail(StatusFailed, profile, "external maintenance connect: %v", err)
	}

	tempDBCreated := false
	ephemeralRolesCreated := false
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cleanCancel()
		if tempDBCreated {
			dropSQL := fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", quotePGIdent(tempDB))
			if _, derr := maintConn.Exec(cleanCtx, dropSQL); derr != nil {
				warn := fmt.Sprintf("WARNING: failed to drop external temp DB %s: %v", tempDB, derr)
				res.Detail = joinDetail(res.Detail, warn)
				if res.Status == StatusVerified {
					res.Status = StatusFailed
					res.ErrorMessage = res.Detail
				}
			}
		}
		if ephemeralRolesCreated {
			dropRoleSQL := fmt.Sprintf("DROP ROLE IF EXISTS %s, %s", quotePGIdent(ephemeralReader), quotePGIdent(ephemeralOwner))
			if _, rerr := maintConn.Exec(cleanCtx, dropRoleSQL); rerr != nil {
				warn := fmt.Sprintf("WARNING: failed to drop ephemeral verify roles %s/%s: %v", ephemeralOwner, ephemeralReader, rerr)
				res.Detail = joinDetail(res.Detail, warn)
				if res.Status == StatusVerified {
					res.Status = StatusFailed
					res.ErrorMessage = res.Detail
				}
			}
		}
		_ = maintConn.Close(cleanCtx)
		if rerr := os.RemoveAll(passDir); rerr != nil {
			res.Detail = joinDetail(res.Detail, "WARNING: external passfile cleanup failed: "+rerr.Error())
		}
	}()

	if _, err := maintConn.Exec(ctx, "CREATE DATABASE "+quotePGIdent(tempDB)); err != nil {
		return fail(StatusFailed, profile, "create external temp DB %s: %v", tempDB, err)
	}
	tempDBCreated = true

	// Build pinned libpq DSN targeting the new temporary database.
	tempCI := *target.Conn
	tempCI.DBName = tempDB
	tempDSN := tempCI.DSNWithHostaddrs(perHostIPs)

	// 8) TimescaleDB pre-restore hook + guaranteed defer post-restore hook (Pi P1-6).
	timescaleRan := false
	timescalePostDone := false
	if hasTimescale {
		createExtSQL := "CREATE EXTENSION IF NOT EXISTS timescaledb;"
		if timescaleSrcVer != "" {
			createExtSQL = fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS timescaledb VERSION '%s';",
				strings.ReplaceAll(timescaleSrcVer, "'", "''"))
		}
		preSQL := createExtSQL + "\nSELECT timescaledb_pre_restore();"
		if _, err := runExternalOutput(ctx, clientBin, env, "psql",
			"-d", tempDSN, "-w", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-c", preSQL); err != nil {
			return fail(StatusFailed, profile, "timescaledb pre-restore hook: %v", err)
		}
		timescaleRan = true
		defer func() {
			if timescalePostDone {
				return
			}
			postCtx, postCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer postCancel()
			_, _ = runExternalOutput(postCtx, clientBin, env, "psql",
				"-d", tempDSN, "-w", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-c", "SELECT timescaledb_post_restore();")
		}()
	}

	// 9) Run pg_restore --exit-on-error --no-owner --no-acl --no-tablespaces,
	// stripping EVENT TRIGGER / SHELL entries (Pi P0-1) and Supabase system ACLs.
	// TimescaleDB restores are always forced to single-threaded (--jobs=1).
	skippedTOC := 0
	skippedUnsafeTOC := 0
	restoreArgs := []string{"--dbname=" + tempDSN, "--no-password", "--exit-on-error", "--no-owner", "--no-acl", "--no-tablespaces"}
	if st, serr := os.Stat(plainPath); (serr == nil && st.IsDir()) || input.ArchiveFormat == "directory_tar" {
		restoreArgs = append(restoreArgs, "--format=directory")
	}
	if input.RestoreJobs > 1 && !hasTimescale {
		jobs := min(input.RestoreJobs, 8)
		restoreArgs = append(restoreArgs, "--jobs="+strconv.Itoa(jobs))
	}
	if parsedTOC != nil && parsedTOC.Parsed {
		filtered, skippedSupa, skippedUnsafe := FilterRestoreTOC(parsedTOC, tocRaw, input.Platform == "supabase")
		filtered, skippedPublic := FilterPublicSchemaTOC(parsedTOC, filtered)
		skippedTOC = skippedSupa
		skippedUnsafeTOC = skippedUnsafe
		if skippedSupa > 0 || skippedUnsafe > 0 || skippedPublic > 0 {
			tocPath := filepath.Join(workDir, "ext-restore.toc")
			if werr := os.WriteFile(tocPath, []byte(filtered), 0o600); werr != nil {
				return fail(StatusFailed, profile, "restore TOC filter: %v", werr)
			}
			restoreArgs = append(restoreArgs, "--use-list="+tocPath)
		}
	} else if tocRaw != "" {
		// Line-level safety fallback when TOC contained an exotic descriptor (Codex P1-1).
		filtered, skippedUnsafe := StripUnsafeTOCLines(tocRaw)
		skippedUnsafeTOC = skippedUnsafe
		if skippedUnsafe > 0 {
			tocPath := filepath.Join(workDir, "ext-restore.toc")
			if werr := os.WriteFile(tocPath, []byte(filtered), 0o600); werr != nil {
				return fail(StatusFailed, profile, "restore TOC filter: %v", werr)
			}
			restoreArgs = append(restoreArgs, "--use-list="+tocPath)
		}
	}
	restoreArgs = append(restoreArgs, plainPath)
	if _, err := runExternalOutput(ctx, clientBin, env, "pg_restore", restoreArgs...); err != nil {
		return fail(StatusFailed, profile, "external pg_restore: %v", err)
	}

	if timescaleRan {
		if _, err := runExternalOutput(ctx, clientBin, env, "psql",
			"-d", tempDSN, "-w", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-c", "SELECT timescaledb_post_restore();"); err != nil {
			return fail(StatusFailed, profile, "timescaledb post-restore hook: %v", err)
		}
		timescalePostDone = true
	}

	// 10) Verify table count, installed extensions, catalog objects, row counts, and SQL checks.
	tblOut, err := runExternalOutput(ctx, clientBin, env, "psql",
		"-d", tempDSN, "-w", "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-c", userTablesSQL)
	if err != nil {
		return fail(StatusFailed, profile, "external consistency check: %v", err)
	}
	tables, err := strconv.ParseInt(strings.TrimSpace(tblOut), 10, 64)
	if err != nil {
		return fail(StatusFailed, profile, "external table count not numeric: %q", tblOut)
	}
	if input.ExpectedTables >= 0 && tables != input.ExpectedTables {
		return fail(StatusFailed, profile,
			"object-set mismatch: manifest declares %d user tables, external restore produced %d",
			input.ExpectedTables, tables)
	}

	extInstalled := len(input.ExpectedExtensions)
	if len(input.ExpectedExtensions) > 0 {
		extOut, err := runExternalOutput(ctx, clientBin, env, "psql",
			"-d", tempDSN, "-w", "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-c", `SELECT extname FROM pg_extension`)
		if err != nil {
			return fail(StatusFailed, profile, "external extension presence check: %v", err)
		}
		installed := make(map[string]bool)
		for line := range strings.SplitSeq(extOut, "\n") {
			installed[strings.TrimSpace(line)] = true
		}
		var missing []string
		for _, e := range input.ExpectedExtensions {
			if !installed[e] {
				missing = append(missing, e)
			}
		}
		if len(missing) > 0 {
			return fail(StatusFailed, profile, "extensions missing after external restore: %s", strings.Join(missing, ", "))
		}
	}

	catOut, err := runExternalOutputStrict(ctx, clientBin, env, maxStructuredOutputBytes, "psql",
		"-d", tempDSN, "-w", "-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1", "-c", catalogAuditSQL)
	if err != nil {
		return fail(StatusFailed, profile, "external deep catalog audit: %v", err)
	}
	cat := parseRestoredCatalog(catOut)

	// Ephemeral database-scoped NOLOGIN role hardening when connected as superuser
	// (Pi Review P0-1: zero pg_read_all_data, zero LOGIN, strictly dropped in defer).
	setLocalRolePrefix := ""
	if probe.IsSuperuser && (len(cat.tables) > 0 || len(input.SQLChecks) > 0) {
		if err := provisionExternalEphemeralRoles(ctx, clientBin, env, tempDSN, ephemeralOwner, ephemeralReader); err != nil {
			return fail(StatusFailed, profile, "provision external ephemeral read-only roles: %v", err)
		}
		ephemeralRolesCreated = true
		setLocalRolePrefix = "SET LOCAL ROLE " + quotePGIdent(ephemeralReader) + ";\n"
	}

	listOut, err := runExternalOutputStrict(ctx, clientBin, env, maxStructuredOutputBytes, "psql",
		"-d", tempDSN, "-w", "-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1", "-c", physTablesListSQL)
	if err != nil {
		return fail(StatusFailed, profile, "external physical table listing: %v", err)
	}
	rowAudit, err := runBudgetedRowAudit(listOut, setLocalRolePrefix, func(sqlText string) (string, error) {
		return runExternalOutput(ctx, clientBin, env, "psql",
			"-d", tempDSN, "-w", "-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1", "-c", sqlText)
	})
	if err != nil {
		return fail(StatusFailed, profile, "external row-count audit: %v", err)
	}

	var sqlResults []SQLCheckResult
	if len(input.SQLChecks) > 0 {
		checks, cerr := NormalizeAndValidateSQLChecks(input.SQLChecks)
		if cerr != nil {
			return fail(StatusFailed, profile, "invalid verification SQL checks: %v", cerr)
		}
		phaseCtx, phaseCancel := context.WithTimeout(ctx, sqlChecksTotalBudget)
		defer phaseCancel()
		sqlResults = make([]SQLCheckResult, 0, len(checks))
		for _, chk := range checks {
			t0 := time.Now()
			qCtx, qCancel := context.WithTimeout(phaseCtx, sqlCheckPerQueryTimeout)
			wrapped := "BEGIN TRANSACTION READ ONLY;\n" +
				setLocalRolePrefix +
				"SET LOCAL search_path = pg_catalog, public;\n" +
				"SET LOCAL statement_timeout = '5s';\n" +
				"SET LOCAL lock_timeout = '2s';\n" +
				"SELECT * FROM (\n" + chk.SQL + "\n) AS _sb_chk LIMIT 2;\n" +
				"ROLLBACK;"
			out, qerr := runExternalOutput(qCtx, clientBin, env, "psql",
				"-d", tempDSN, "-w", "-X", "-q", "-At", "-F", "\x1f", "-v", "ON_ERROR_STOP=1", "-c", wrapped)
			qCancel()

			r := SQLCheckResult{
				Name:       chk.Name,
				Expect:     chk.Expect,
				DurationMs: time.Since(t0).Milliseconds(),
			}
			if qerr != nil {
				r.Passed = false
				r.Error = truncateCheckMsg(qerr.Error(), 300)
				r.Detail = "query error"
			} else {
				evaluateSQLCheckOutput(out, chk.Expect, &r)
			}
			sqlResults = append(sqlResults, r)
		}
	}

	report, deepFailures := evaluateDeepChecks(parsedTOC, skippedTOC, cat, rowAudit, input, extInstalled, sqlResults)
	report.VerifierMode = "external"
	report.TimescaleDBHooks = timescaleRan
	report.ChecksSkipped = []string{"acl"}
	if skippedUnsafeTOC > 0 {
		report.ChecksSkipped = append(report.ChecksSkipped, "event_trigger")
		report.Warnings = append(report.Warnings, fmt.Sprintf("stripped %d EVENT TRIGGER / SHELL TOC entr(y/ies) during restore verification for safety", skippedUnsafeTOC))
	}
	if timescaleRan {
		report.Warnings = append(report.Warnings, "TimescaleDB internal chunk schemas (_timescaledb_internal) are excluded from per-table row counts; use custom SQL checks to assert hypertable row counts")
	}
	if !report.TOCParsed && report.Objects.TablesRestored == 0 && tables > 0 {
		report.Objects.TablesRestored = int(tables)
	}

	if len(deepFailures) > 0 {
		msg := strings.Join(deepFailures, "; ")
		return Result{
			Status:        StatusFailed,
			Detail:        msg,
			ErrorMessage:  msg,
			TablesFound:   tables,
			RowsFound:     report.Rows.TotalRestored,
			Duration:      time.Since(start),
			ServerVersion: probe.ServerVersion,
			Profile:       profile,
			Report:        report,
		}
	}

	return Result{
		Status:        StatusVerified,
		TablesFound:   tables,
		RowsFound:     report.Rows.TotalRestored,
		Duration:      time.Since(start),
		ServerVersion: probe.ServerVersion,
		Profile:       profile,
		Detail:        verifiedDetailExternal(input, tables, profile, report),
		Report:        report,
	}
}

// provisionExternalEphemeralRoles creates per-run NOLOGIN ephemeral roles on an
// external superuser target and grants USAGE/SELECT ONLY inside the current
// temporary database (never pg_read_all_data — Pi Review P0-1).
func provisionExternalEphemeralRoles(ctx context.Context, clientBin string, env []string, tempDSN, ownerRole, readerRole string) error {
	oLit := "'" + strings.ReplaceAll(ownerRole, "'", "''") + "'"
	rLit := "'" + strings.ReplaceAll(readerRole, "'", "''") + "'"
	oIdent := quotePGIdent(ownerRole)
	rIdent := quotePGIdent(readerRole)

	sqlText := fmt.Sprintf(`
DO $sb_ext_harden$
DECLARE
    rec RECORD;
BEGIN
    EXECUTE 'CREATE ROLE %s NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS';
    EXECUTE 'CREATE ROLE %s NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT BYPASSRLS';

    FOR rec IN
        SELECT c.relkind, n.nspname, c.relname
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        JOIN pg_roles r ON r.oid = c.relowner
        WHERE r.rolsuper
          AND n.nspname NOT IN (`+pgclient.ExcludedInternalSchemasSQL+`)
          AND n.nspname NOT LIKE 'pg_temp_%%'
          AND n.nspname NOT LIKE 'pg_toast_temp_%%'
          AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
          AND NOT EXISTS (
              SELECT 1 FROM pg_depend d
              WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
          )
          AND (c.relkind <> 'S' OR NOT EXISTS (
              SELECT 1 FROM pg_depend d
              WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i')
          ))
        ORDER BY CASE c.relkind WHEN 'p' THEN 1 WHEN 'r' THEN 2 ELSE 3 END, n.nspname, c.relname
    LOOP
        CASE rec.relkind
            WHEN 'v' THEN
                EXECUTE format('ALTER VIEW %%I.%%I OWNER TO %%I', rec.nspname, rec.relname, %s);
            WHEN 'm' THEN
                EXECUTE format('ALTER MATERIALIZED VIEW %%I.%%I OWNER TO %%I', rec.nspname, rec.relname, %s);
            WHEN 'S' THEN
                EXECUTE format('ALTER SEQUENCE %%I.%%I OWNER TO %%I', rec.nspname, rec.relname, %s);
            WHEN 'f' THEN
                EXECUTE format('ALTER FOREIGN TABLE %%I.%%I OWNER TO %%I', rec.nspname, rec.relname, %s);
            ELSE
                EXECUTE format('ALTER TABLE %%I.%%I OWNER TO %%I', rec.nspname, rec.relname, %s);
        END CASE;
    END LOOP;

    FOR rec IN
        SELECT p.prokind, n.nspname, p.proname, pg_get_function_identity_arguments(p.oid) AS args
        FROM pg_proc p
        JOIN pg_namespace n ON n.oid = p.pronamespace
        JOIN pg_roles r ON r.oid = p.proowner
        WHERE r.rolsuper
          AND n.nspname NOT IN (`+pgclient.ExcludedInternalSchemasSQL+`)
          AND n.nspname NOT LIKE 'pg_temp_%%'
    LOOP
        CASE rec.prokind
            WHEN 'p' THEN
                EXECUTE format('ALTER PROCEDURE %%I.%%I(%%s) OWNER TO %%I', rec.nspname, rec.proname, rec.args, %s);
            WHEN 'a' THEN
                EXECUTE format('ALTER AGGREGATE %%I.%%I(%%s) OWNER TO %%I', rec.nspname, rec.proname, rec.args, %s);
            ELSE
                EXECUTE format('ALTER FUNCTION %%I.%%I(%%s) OWNER TO %%I', rec.nspname, rec.proname, rec.args, %s);
        END CASE;
    END LOOP;

    -- Grant database-local USAGE + SELECT ONLY (never cross-database pg_read_all_data).
    FOR rec IN
        SELECT nspname FROM pg_namespace
        WHERE nspname NOT IN (`+pgclient.ExcludedInternalSchemasSQL+`)
          AND nspname NOT LIKE 'pg_temp_%%'
          AND nspname NOT LIKE 'pg_toast_temp_%%'
    LOOP
        EXECUTE format('GRANT USAGE ON SCHEMA %%I TO %%I', rec.nspname, %s);
        EXECUTE format('GRANT SELECT ON ALL TABLES IN SCHEMA %%I TO %%I', rec.nspname, %s);
        EXECUTE format('GRANT SELECT ON ALL SEQUENCES IN SCHEMA %%I TO %%I', rec.nspname, %s);
    END LOOP;
END
$sb_ext_harden$;
`, oIdent, rIdent, oLit, oLit, oLit, oLit, oLit, oLit, oLit, oLit, rLit, rLit, rLit)

	_, err := runExternalOutput(ctx, clientBin, env, "psql",
		"-d", tempDSN, "-w", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-c", sqlText)
	return err
}

func unionExtensions(manifestExts []string, parsed *ParsedTOC) []string {
	seen := make(map[string]struct{}, len(manifestExts))
	var out []string
	for _, e := range manifestExts {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if _, dup := seen[e]; !dup {
			seen[e] = struct{}{}
			out = append(out, e)
		}
	}
	if parsed != nil && parsed.Parsed {
		for e := range parsed.Extensions {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if _, dup := seen[e]; !dup {
				seen[e] = struct{}{}
				out = append(out, e)
			}
		}
	}
	sort.Strings(out)
	return out
}

func verifiedDetailExternal(input Input, tables int64, profile string, rep *VerifyReport) string {
	base := verifiedDetail(input, tables, "", rep)
	// Replace embedded prefix with the honest external profile + explicit acl=skipped note.
	if idx := strings.Index(base, "): "); idx > 0 {
		base = base[idx+3:]
	}
	extra := "; external mode (--no-acl: ACL/roles skipped)"
	if rep != nil && rep.TimescaleDBHooks {
		extra += "; TimescaleDB pre/post_restore hooks applied"
	}
	return fmt.Sprintf("restored into external PostgreSQL (%s): %s%s", profile, base, extra)
}
