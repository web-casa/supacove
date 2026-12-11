package dumper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/pgclient"
)

// GlobalsResult describes the optional companion pg_dumpall --globals-only
// encrypted export produced alongside a database backup.
type GlobalsResult struct {
	ArtifactPath          string
	SHA256                string
	SizeBytes             int64
	IncludesRolePasswords bool
	Warning               string
}

var pgDumpAllVersionRe = regexp.MustCompile(`pg_dumpall \(PostgreSQL\) (\d+)`)

func probeDumpAllMajor(bin string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return 0, err
	}
	m := pgDumpAllVersionRe.FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil {
		return 0, errors.New("unrecognized pg_dumpall --version output")
	}
	return strconv.Atoi(m[1])
}

// findDumpAll locates pg_dumpall alongside pgDumpBin (keeping major version
// matched to the selected pg_dump) before falling back to PATH with a major
// version floor check (Pi-1 P2-11b).
func (c *Config) findDumpAll(pgDumpBin string, minMajor int) (string, error) {
	if c.BinDirOverride != "" {
		cand := filepath.Join(c.BinDirOverride, "pg_dumpall")
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
		return "", fmt.Errorf("pg_dumpall not found in %s", c.BinDirOverride)
	}
	if pgDumpBin != "" {
		cand := filepath.Join(filepath.Dir(pgDumpBin), "pg_dumpall")
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	if p, err := exec.LookPath("pg_dumpall"); err == nil {
		if minMajor > 0 {
			if maj, perr := probeDumpAllMajor(p); perr != nil || maj < minMajor {
				return "", fmt.Errorf("pg_dumpall in PATH (%s) does not satisfy minimum major %d", p, minMajor)
			}
		}
		return p, nil
	}
	return "", errors.New("pg_dumpall binary not found")
}

// RunGlobals runs pg_dumpall --globals-only against t.Conn and streams its SQL
// directly through age encryption into backup-job<jobID>.globals.sql.age.
//
// Superuser probe (Pi Review P1-11):
//   - If the connected role is a superuser, exports full globals including role
//     password hashes (IncludesRolePasswords=true).
//   - Otherwise passes --no-role-passwords (IncludesRolePasswords=false).
//   - If a restricted managed PostgreSQL host still denies pg_dumpall, returns
//     a non-fatal GlobalsResult with Warning populated so the primary database
//     backup still succeeds honestly.
func (c *Config) RunGlobals(ctx context.Context, jobID int64, t Target, pgDumpBin string) (res *GlobalsResult, err error) {
	if t.Recipient == "" {
		return nil, errors.New("age recipient not configured")
	}
	dumpAllBin, err := c.findDumpAll(pgDumpBin, t.ServerMajor)
	if err != nil {
		return &GlobalsResult{Warning: "companion globals skipped: " + err.Error()}, nil
	}

	// Enforce remaining staging quota budget so companion globals can never
	// silently breach SB_STAGING_QUOTA_BYTES (Pi-2 P2-6).
	var writerBudget int64
	if c.QuotaBytes > 0 {
		used, serr := c.spaceCheck()
		if serr != nil {
			return &GlobalsResult{Warning: "companion globals skipped (staging budget): " + serr.Error()}, nil
		}
		writerBudget = c.QuotaBytes - used
		if writerBudget <= 0 {
			return &GlobalsResult{Warning: "companion globals skipped: staging budget exhausted"}, nil
		}
	}

	isSuper := false
	if c.BinDirOverride == "" {
		if super, serr := pgclient.IsSuperuser(ctx, t.Conn); serr == nil {
			isSuper = super
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}

	dsn, err := c.guardedDSN(ctx, t.Conn)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return &GlobalsResult{Warning: "companion globals skipped (network resolution): " + err.Error()}, nil
	}

	if err := os.MkdirAll(c.StagingDir, 0o700); err != nil {
		return nil, err
	}
	passDir, err := os.MkdirTemp(c.StagingDir, "job-creds-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr := os.RemoveAll(passDir); rerr != nil {
			err = errors.Join(err, fmt.Errorf("globals PGPASSFILE removal failed: %w", rerr))
		}
	}()
	if err := os.Chmod(passDir, 0o700); err != nil { //nolint:gosec // G302: 0700 required for PGPASSFILE dir
		return nil, err
	}
	passFile := filepath.Join(passDir, "pgpass")
	var passLines strings.Builder
	// pg_dumpall connects to the database specified in -d and/or default
	// maintenance DB; wildcard dbname=* covers both for all configured hosts.
	for _, ep := range t.Conn.AllHosts() {
		fmt.Fprintf(&passLines, "%s:%s:*:%s:%s\n",
			libpqField(ep.Host), libpqField(ep.Port),
			libpqField(t.Conn.User), libpqField(t.Conn.Password))
	}
	if err := os.WriteFile(passFile, []byte(passLines.String()), 0o600); err != nil {
		return nil, err
	}

	tmpPath := filepath.Join(c.StagingDir, fmt.Sprintf("backup-job%d.globals.sql.age.inprogress", jobID))
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	args := []string{"--globals-only", "--no-password"}
	if !isSuper {
		args = append(args, "--no-role-passwords")
	}
	args = append(args, "-d", dsn)

	childEnv := filterEnv(os.Environ(), "PG")
	childEnv = append(childEnv, "PGPASSFILE="+passFile, "LC_ALL=C")
	if ca := pgclient.RootCAFile(); ca != "" && pgclient.NeedsRootCA(t.Conn.SSLMode) {
		childEnv = append(childEnv, "PGSSLROOTCERT="+ca)
	}

	cmd := exec.CommandContext(ctx, dumpAllBin, args...)
	cmd.Env = childEnv
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second

	dumpOut, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = dumpOut.Close()
		return nil, err
	}

	hasher := sha256.New()
	counter := &countingWriter{w: tmp, quota: writerBudget}
	encTarget := io.MultiWriter(counter, hasher)

	if err := cmd.Start(); err != nil {
		return &GlobalsResult{Warning: "companion globals failed to start pg_dumpall: " + err.Error()}, nil
	}

	var wg sync.WaitGroup
	var encErr, stderrErr error
	stderrData := make([]byte, 0, stderrKeep)
	stderrMu := sync.Mutex{}
	stderrTruncated := false

	wg.Go(func() {
		encErr = agekey.EncryptStream(t.Recipient, dumpOut, encTarget)
		if encErr != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	wg.Go(func() {
		buf := make([]byte, 16<<10)
		total := 0
		for {
			n, rerr := stderrPipe.Read(buf)
			stderrMu.Lock()
			keep := n
			if total < stderrKeep {
				if room := stderrKeep - total; keep > room {
					keep = room
				}
			} else {
				keep = 0
			}
			if keep > 0 {
				stderrData = append(stderrData, buf[:keep]...)
			}
			total += n
			if total > stderrKeep {
				stderrTruncated = true
			}
			stderrMu.Unlock()
			if rerr != nil {
				if rerr != io.EOF {
					stderrErr = rerr
				}
				return
			}
		}
	})

	wg.Wait()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	stderrMu.Lock()
	excerpt := strings.TrimSpace(excerptOf(stderrData, stderrTruncated, t.Conn.Password))
	stderrMu.Unlock()

	if stderrErr != nil {
		return &GlobalsResult{Warning: fmt.Sprintf("companion globals stderr read error: %v", stderrErr)}, nil
	}
	if waitErr != nil || encErr != nil {
		reason := excerpt
		if reason == "" && waitErr != nil {
			reason = waitErr.Error()
		}
		if reason == "" && encErr != nil {
			reason = encErr.Error()
		}
		return &GlobalsResult{
			IncludesRolePasswords: isSuper,
			Warning:               "companion globals export failed (primary database backup unaffected): " + pgclient.SanitizeMessage(reason),
		}, nil
	}

	if err := tmp.Sync(); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	finalPath := strings.TrimSuffix(tmpPath, ".inprogress")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, err
	}
	if err := syncDir(c.StagingDir); err != nil {
		return nil, err
	}
	committed = true

	st, err := os.Stat(finalPath)
	if err != nil {
		return nil, err
	}
	return &GlobalsResult{
		ArtifactPath:          finalPath,
		SHA256:                hex.EncodeToString(hasher.Sum(nil)),
		SizeBytes:             st.Size(),
		IncludesRolePasswords: isSuper,
	}, nil
}
