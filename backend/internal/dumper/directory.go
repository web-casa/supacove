package dumper

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/web-casa/supacove/backend/internal/agekey"
	"github.com/web-casa/supacove/backend/internal/pgclient"
)

const minDirectoryDumpFreeBytes int64 = 512 << 20 // 512 MiB

func (c *Config) resolveDumpWorkDir() string {
	if c.DumpWorkDir != "" {
		return c.DumpWorkDir
	}
	return filepath.Join(filepath.Dir(c.StagingDir), "dumpwork")
}

// sweepStaleDumpWork removes any leftover job-dumpdir-* directories in
// dumpWorkDir before a parallel dump starts (Pi Review P1-1 / P2-8).
func sweepStaleDumpWork(dumpWorkDir string) {
	entries, err := os.ReadDir(dumpWorkDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "job-dumpdir-") {
			_ = os.RemoveAll(filepath.Join(dumpWorkDir, e.Name()))
		}
	}
}

func availBytesAt(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	var avail int64 = math.MaxInt64
	if st.Bsize > 0 && st.Bavail <= uint64(math.MaxInt64)/uint64(st.Bsize) {
		avail = int64(st.Bavail * uint64(st.Bsize)) //nolint:gosec // G115: bounds-checked above
	}
	return avail, nil
}

// runDirectoryTar executes a parallel `pg_dump --format=directory --jobs=N`
// into an ephemeral plaintext directory under `<dataDir>/dumpwork` (outside
// StagingDir so ciphertext quotas are never polluted by transient plaintext),
// then streams a deterministic tar archive directly through age encryption into
// `backup-job<id>.dir.tar.age` (atomic rename + fsync, zero intermediate .tar).
func (c *Config) runDirectoryTar(ctx context.Context, jobID int64, t Target, bin string, clientMajor int, toolVersion string, writerBudget int64) (res *Result, err error) {
	dumpJobs := t.DumpJobs
	if dumpJobs < 2 {
		dumpJobs = 2
	}
	if dumpJobs > 8 {
		dumpJobs = 8
	}

	dumpWorkDir := c.resolveDumpWorkDir()
	if err := os.MkdirAll(dumpWorkDir, 0o700); err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: fmt.Errorf("create dumpwork dir: %w", err)}
	}
	sweepStaleDumpWork(dumpWorkDir)

	// Disk headroom precheck on dumpWorkDir: >= max(2 * sourcePhysicalBytes, 512 MiB).
	// In fake-binary tests with explicit FreeFloor, honor FreeFloor as minimum.
	minFree := minDirectoryDumpFreeBytes
	if c.BinDirOverride != "" && c.FreeFloor > 0 && c.FreeFloor < minFree {
		minFree = c.FreeFloor
	}
	if t.SourceDBBytes > 0 {
		need := t.SourceDBBytes * 2
		if need > minFree {
			minFree = need
		}
	}
	avail, err := availBytesAt(dumpWorkDir)
	if err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: fmt.Errorf("statfs dumpwork: %w", err)}
	}
	if avail < minFree {
		return nil, &Classified{
			Class: pgclient.ClassDisk,
			Err:   fmt.Errorf("%w: dumpwork has %d bytes free, parallel -Fd dump requires at least %d bytes", ErrStagingFull, avail, minFree),
		}
	}

	// Watchdog: enforce staging ciphertext quota AND dumpwork free floor.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	freeFloor := c.FreeFloor
	if freeFloor <= 0 {
		freeFloor = 64 << 20
	}
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-stopWatch:
				return
			case <-tick.C:
				if a, aerr := availBytesAt(dumpWorkDir); aerr == nil && a < freeFloor {
					cancelRun()
					return
				}
				if c.QuotaBytes > 0 {
					var used int64
					_ = filepath.WalkDir(c.StagingDir, func(_ string, d os.DirEntry, err error) error {
						if err != nil || d.IsDir() {
							return nil
						}
						if info, ierr := d.Info(); ierr == nil {
							used += info.Size()
						}
						return nil
					})
					if used > c.QuotaBytes {
						cancelRun()
						return
					}
				}
			}
		}
	}()

	// Dedicated ephemeral parent directory in dumpwork (0700), always deleted.
	workParent, err := os.MkdirTemp(dumpWorkDir, fmt.Sprintf("job-dumpdir-%d-", jobID))
	if err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	defer func() {
		if rerr := os.RemoveAll(workParent); rerr != nil {
			err = errors.Join(err, fmt.Errorf("dumpwork cleanup failed for %s: %w", workParent, rerr))
		}
	}()
	if err := os.Chmod(workParent, 0o700); err != nil { //nolint:gosec // G302: 0700 required for plaintext dumpwork
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	dumpDir := filepath.Join(workParent, "dump")

	// Dedicated PGPASSFILE dir (0700), always deleted.
	passDir, err := os.MkdirTemp(c.StagingDir, "job-creds-")
	if err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	defer func() {
		if rerr := os.RemoveAll(passDir); rerr != nil {
			err = errors.Join(err, fmt.Errorf("PGPASSFILE REMOVAL FAILED for %s: %w", passDir, rerr))
		}
	}()
	if err := os.Chmod(passDir, 0o700); err != nil { //nolint:gosec // G302: 0700 required for PGPASSFILE dir
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	passFile := filepath.Join(passDir, "pgpass")
	var passLines strings.Builder
	for _, ep := range t.Conn.AllHosts() {
		fmt.Fprintf(&passLines, "%s:%s:%s:%s:%s\n",
			libpqField(ep.Host), libpqField(ep.Port), libpqField(t.Conn.DBName),
			libpqField(t.Conn.User), libpqField(t.Conn.Password))
	}
	if err := os.WriteFile(passFile, []byte(passLines.String()), 0o600); err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}

	childEnv := filterEnv(os.Environ(), "PG")
	childEnv = append(childEnv, "PGPASSFILE="+passFile, "LC_ALL=C")
	if ca := pgclient.RootCAFile(); ca != "" && pgclient.NeedsRootCA(t.Conn.SSLMode) {
		childEnv = append(childEnv, "PGSSLROOTCERT="+ca)
	}

	dsn, err := c.guardedDSN(runCtx, t.Conn)
	if err != nil {
		return nil, &Classified{Class: pgclient.ClassNetwork, Err: err}
	}

	args := []string{
		"--format=directory",
		"--jobs=" + strconv.Itoa(dumpJobs),
		"--no-password",
		"--file=" + dumpDir,
	}
	effectiveCompress := "zlib/gzip (directory-format default)"
	if c.DumpCompress != "" {
		args = append(args, "--compress="+c.DumpCompress)
		effectiveCompress = c.DumpCompress
	}
	includeStats := false
	if c.DumpStatistics && clientMajor >= 18 && t.ServerMajor >= 18 {
		args = append(args, "--statistics")
		includeStats = true
	}
	args = appendFilterArgs(args, t)
	args = append(args, "-d", dsn)

	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Env = childEnv
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, &Classified{Class: pgclient.ClassUnknown, Err: err}
	}
	if err := cmd.Start(); err != nil {
		return nil, &Classified{Class: pgclient.ClassClientVer, Err: err}
	}

	var stderrErr error
	stderrData := make([]byte, 0, stderrKeep)
	stderrTruncated := false
	var wg sync.WaitGroup
	wg.Go(func() {
		buf := make([]byte, 32<<10)
		total := 0
		for {
			n, rerr := stderrPipe.Read(buf)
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
		return nil, &Classified{Class: pgclient.ClassUnknown, Err: ctx.Err()}
	}
	if runCtx.Err() != nil {
		return nil, &Classified{Class: pgclient.ClassDisk,
			Err: fmt.Errorf("%w (disk floor or staging budget exceeded mid-dump)", ErrStagingFull)}
	}
	excerpt := excerptOf(stderrData, stderrTruncated, t.Conn.Password)
	if stderrErr != nil {
		return nil, &Classified{Class: pgclient.ClassUnknown, Err: fmt.Errorf("read pg_dump stderr: %w", stderrErr)}
	}
	if waitErr != nil {
		return nil, &Classified{Class: classifyDumpFailure(excerpt), Err: fmt.Errorf("%w: %w", ErrDumpFailed, waitErr)}
	}

	// Verify toc.dat was produced and non-empty.
	tocInfo, err := os.Stat(filepath.Join(dumpDir, "toc.dat"))
	if err != nil || !tocInfo.Mode().IsRegular() || tocInfo.Size() == 0 {
		return nil, &Classified{Class: pgclient.ClassUnknown,
			Err: fmt.Errorf("%w: pg_dump -Fd completed without a valid toc.dat", ErrDumpFailed)}
	}

	// Stream deterministic tar of dumpDir directly through age encryption into
	// backup-job<id>.dir.tar.age.inprogress (zero intermediate .tar file).
	tmpPath := filepath.Join(c.StagingDir, fmt.Sprintf("backup-job%d.dir.tar.age.inprogress", jobID))
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	counter := &countingWriter{w: tmp, quota: writerBudget}
	encTarget := io.MultiWriter(counter, hasher)

	pr, pw := io.Pipe()
	tarCounter := &countingReader{r: pr}
	var tarErr error
	var encWg sync.WaitGroup
	encWg.Go(func() {
		tarErr = streamDirAsTar(runCtx, dumpDir, pw)
		_ = pw.CloseWithError(tarErr)
	})
	encErr := agekey.EncryptStream(t.Recipient, tarCounter, encTarget)
	_ = pr.Close()
	encWg.Wait()

	if ctx.Err() != nil {
		return nil, &Classified{Class: pgclient.ClassUnknown, Err: ctx.Err()}
	}
	if runCtx.Err() != nil {
		return nil, &Classified{Class: pgclient.ClassDisk,
			Err: fmt.Errorf("%w (staging budget exceeded while encrypting directory archive)", ErrStagingFull)}
	}
	if encErr != nil {
		if errors.Is(encErr, errQuotaExceeded) {
			return nil, &Classified{Class: pgclient.ClassDisk,
				Err: fmt.Errorf("%w: ciphertext exceeded %d bytes mid-stream", ErrStagingFull, c.QuotaBytes)}
		}
		return nil, &Classified{Class: pgclient.ClassUnknown, Err: fmt.Errorf("%w: %w", ErrEncrypt, encErr)}
	}
	if tarErr != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: fmt.Errorf("pack directory dump tar: %w", tarErr)}
	}

	if err := tmp.Sync(); err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	if err := tmp.Close(); err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	finalPath := strings.TrimSuffix(tmpPath, ".inprogress")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	if err := syncDir(c.StagingDir); err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	committed = true

	st, err := os.Stat(finalPath)
	if err != nil {
		return nil, &Classified{Class: pgclient.ClassDisk, Err: err}
	}
	minRestoreMajor := max(t.ServerMajor, clientMajor)
	if includeStats && minRestoreMajor < 18 {
		minRestoreMajor = 18
	}
	if c.DumpCompress != "" && minRestoreMajor < 16 {
		minRestoreMajor = 16
	}
	minTargetMajor := t.ServerMajor
	if includeStats && minTargetMajor < 18 {
		minTargetMajor = 18
	}
	return &Result{
		ArtifactPath:      finalPath,
		ArchiveFormat:     "directory_tar",
		DumpJobs:          dumpJobs,
		DumpBinPath:       bin,
		SHA256:            hex.EncodeToString(hasher.Sum(nil)),
		SizeBytes:         st.Size(),
		DumpToolVer:       toolVersion,
		ClientMajor:       clientMajor,
		Compression:       effectiveCompress,
		IncludeStatistics: includeStats,
		MinRestoreMajor:   minRestoreMajor,
		MinTargetMajor:    minTargetMajor,
		EncryptedTo:       agekey.Fingerprint(t.Recipient),
		PlaintextArc:      tarCounter.n,
		StdErrExcerpt:     excerpt,
	}, nil
}

// Producer-side filename allowlist matching verifier/archive.go so any
// unexpected pg_dump -Fd file fails fast at backup time instead of producing
// an archive that restore verification or restore.sh would later reject (Pi-1 P2-2).
var (
	fdProdTocDatRe   = regexp.MustCompile(`^toc\.dat$`)
	fdProdTableDatRe = regexp.MustCompile(`^[0-9]+\.dat(\.(gz|lz4|zst))?$`)
	fdProdBlobDatRe  = regexp.MustCompile(`^blob_[0-9]+\.dat(\.(gz|lz4|zst))?$`)
	fdProdBlobsTocRe = regexp.MustCompile(`^blobs(_[0-9]+)?\.toc$`)
)

func isAllowedProdPGDumpEntry(name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") || filepath.Base(name) != name {
		return false
	}
	return fdProdTocDatRe.MatchString(name) ||
		fdProdTableDatRe.MatchString(name) ||
		fdProdBlobDatRe.MatchString(name) ||
		fdProdBlobsTocRe.MatchString(name)
}

// streamDirAsTar writes all regular files inside dumpDir in sorted filename
// order into w as a flat POSIX tar stream with zero-trust normalized headers.
func streamDirAsTar(ctx context.Context, dumpDir string, w io.Writer) error {
	entries, err := os.ReadDir(dumpDir)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)

	tw := tar.NewWriter(w)
	for _, name := range names {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isAllowedProdPGDumpEntry(name) {
			return fmt.Errorf("unexpected file %q in pg_dump -Fd directory (outside allowlist)", name)
		}
		full := filepath.Join(dumpDir, name)
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected non-regular entry %q in pg_dump directory", name)
		}
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o600,
			Size:     info.Size(),
			ModTime:  info.ModTime().UTC(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != info.Size() {
			return fmt.Errorf("short read on %q (%d vs %d)", name, n, info.Size())
		}
	}
	return tw.Close()
}
