package storage

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/web-casa/supacove/backend/internal/netguard"
)

const (
	sftpDialTimeout        = 15 * time.Second
	sftpHandshakeTimeout   = 20 * time.Second
	sftpMaxConcurrency     = 2
	sftpMaxReadConcurrency = 4
	sftpTempPrefix         = ".supacove-tmp-"
	hierMaxListDepth       = 16
	hierMaxListObjects     = 100_000
	hierMaxListDuration    = 5 * time.Minute
)

// modernSSHHostKeyAlgos restricts SSH host key negotiation to modern algorithms
// (explicitly excluding legacy SHA-1 ssh-rsa and ssh-dss).
var modernSSHHostKeyAlgos = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512,
	ssh.KeyAlgoRSASHA256,
}

// SFTPProbeResult is returned by ProbeSFTPHostKey so administrators can inspect
// and pin a server's SSH host key fingerprint before creating a destination.
type SFTPProbeResult struct {
	Endpoint    string `json:"endpoint"`
	Fingerprint string `json:"fingerprint"`
	KeyType     string `json:"keyType"`
	PublicKey   string `json:"publicKey"`
}

// parseSSHSigner parses an OpenSSH/PEM private key, using passphrase when non-empty.
func parseSSHSigner(pemText, passphrase string) (ssh.Signer, error) {
	raw := []byte(strings.TrimSpace(pemText))
	if passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(raw, []byte(passphrase))
	}
	return ssh.ParsePrivateKey(raw)
}

// buildHostKeyCallback constructs a strict pinned HostKeyCallback (or explicit
// opt-in skip only when InsecureSkipHostKey is true and HostKey is empty).
func buildHostKeyCallback(cfg Config, logger *slog.Logger) (ssh.HostKeyCallback, error) {
	pinned := strings.TrimSpace(cfg.HostKey)
	if pinned == "" {
		if cfg.InsecureSkipHostKey {
			if logger != nil {
				logger.Warn("SFTP host key verification is explicitly disabled (insecureSkipHostKey=true); vulnerable to MITM",
					"endpoint", cfg.Endpoint)
			}
			//nolint:gosec // G106: explicit administrator opt-in (default is fail-closed pinned hostKey)
			return ssh.InsecureIgnoreHostKey(), nil
		}
		return nil, errors.New("SSH host key fingerprint is required")
	}
	if strings.HasPrefix(pinned, "SHA256:") {
		want := pinned
		return func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got := ssh.FingerprintSHA256(key)
			if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
				return fmt.Errorf("SSH host key fingerprint mismatch: server presented %s, expected %s", got, want)
			}
			return nil
		}, nil
	}
	wantKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pinned))
	if err != nil {
		return nil, fmt.Errorf("parse pinned SSH host key: %w", err)
	}
	wantWire := wantKey.Marshal()
	wantFP := ssh.FingerprintSHA256(wantKey)
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if subtle.ConstantTimeCompare(key.Marshal(), wantWire) != 1 {
			return fmt.Errorf("SSH host key mismatch: server presented %s (%s), expected %s",
				key.Type(), ssh.FingerprintSHA256(key), wantFP)
		}
		return nil
	}, nil
}

// dialGuardedTCP dials addr through netguard.DialControl with strict timeouts.
func dialGuardedTCP(ctx context.Context, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   sftpDialTimeout,
		KeepAlive: 30 * time.Second,
		Control:   netguard.DialControl,
	}
	return dialer.DialContext(ctx, "tcp", addr)
}

// ProbeSFTPHostKey connects to an SFTP endpoint (guarded by netguard.DialControl)
// solely to complete the SSH key exchange and capture the server's public key
// and SHA-256 fingerprint. It never authenticates or sends credentials.
func ProbeSFTPHostKey(ctx context.Context, rawEndpoint string) (*SFTPProbeResult, error) {
	endpoint, err := NormalizeSFTPEndpoint(rawEndpoint)
	if err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, sftpHandshakeTimeout)
	defer cancel()

	rawConn, err := dialGuardedTCP(probeCtx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("connect SFTP host: %w", err)
	}
	defer func() { _ = rawConn.Close() }()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-probeCtx.Done():
			_ = rawConn.Close()
		case <-done:
		}
	}()

	var captured ssh.PublicKey
	errSentinel := errors.New("host key captured")
	sshCfg := &ssh.ClientConfig{
		User:              "supacove-probe",
		Auth:              []ssh.AuthMethod{},
		HostKeyAlgorithms: modernSSHHostKeyAlgos,
		Timeout:           sftpHandshakeTimeout,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			captured = key
			return errSentinel
		},
	}
	c, chans, reqs, hsErr := ssh.NewClientConn(rawConn, endpoint, sshCfg)
	if c != nil {
		_ = c.Close()
		go ssh.DiscardRequests(reqs)
		go func() {
			for ch := range chans {
				_ = ch.Reject(ssh.Prohibited, "probe only")
			}
		}()
	}
	if captured == nil {
		if hsErr != nil {
			return nil, fmt.Errorf("SSH handshake failed: %w", hsErr)
		}
		return nil, errors.New("SSH server did not present a host key")
	}
	return &SFTPProbeResult{
		Endpoint:    endpoint,
		Fingerprint: ssh.FingerprintSHA256(captured),
		KeyType:     captured.Type(),
		PublicKey:   strings.TrimSpace(string(ssh.MarshalAuthorizedKey(captured))),
	}, nil
}

// SFTPStore implements Backend, DiagnosticTester, and io.Closer over SSH/SFTP.
type SFTPStore struct {
	cfg     Config
	logger  *slog.Logger
	sem     chan struct{} // write/delete/list concurrency
	readSem chan struct{} // read/proxy-download concurrency (isolated from writes)
	closed  bool
	closeMu sync.Mutex
}

// NewSFTP validates cfg and constructs an SFTPStore.
func NewSFTP(_ context.Context, cfg Config, logger *slog.Logger) (*SFTPStore, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Platform != PlatformSFTP {
		return nil, fmt.Errorf("NewSFTP called with platform %q", cfg.Platform)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &SFTPStore{
		cfg:     cfg,
		logger:  logger,
		sem:     make(chan struct{}, sftpMaxConcurrency),
		readSem: make(chan struct{}, sftpMaxReadConcurrency),
	}, nil
}

// Close marks the backend closed; individual per-operation sessions are closed
// immediately upon operation completion.
func (s *SFTPStore) Close() error {
	s.closeMu.Lock()
	s.closed = true
	s.closeMu.Unlock()
	return nil
}

// Prefix implements Backend.
func (s *SFTPStore) Prefix() string { return s.cfg.Prefix }

func (s *SFTPStore) acquire(ctx context.Context) error {
	s.closeMu.Lock()
	closed := s.closed
	s.closeMu.Unlock()
	if closed {
		return errors.New("sftp backend is closed")
	}
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SFTPStore) release() { <-s.sem }

func (s *SFTPStore) acquireRead(ctx context.Context) error {
	s.closeMu.Lock()
	closed := s.closed
	s.closeMu.Unlock()
	if closed {
		return errors.New("sftp backend is closed")
	}
	select {
	case s.readSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SFTPStore) releaseRead() { <-s.readSem }

type sftpSession struct {
	rawConn net.Conn
	sshCli  *ssh.Client
	client  *sftp.Client
	baseDir string
	stopWD  func()
}

func (sess *sftpSession) Close() error {
	if sess.stopWD != nil {
		sess.stopWD()
	}
	var errs []error
	if sess.client != nil {
		if err := sess.client.Close(); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if sess.sshCli != nil {
		if err := sess.sshCli.Close(); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *SFTPStore) openSession(ctx context.Context) (*sftpSession, error) {
	hkcb, err := buildHostKeyCallback(s.cfg, s.logger)
	if err != nil {
		return nil, err
	}
	var authMethods []ssh.AuthMethod
	switch s.cfg.AuthMode {
	case AuthModePassword:
		authMethods = []ssh.AuthMethod{ssh.Password(s.cfg.SecretKey)}
	case AuthModePrivateKey:
		signer, err := parseSSHSigner(s.cfg.SecretKey, s.cfg.Passphrase)
		if err != nil {
			return nil, fmt.Errorf("parse SFTP private key: %w", err)
		}
		authMethods = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	default:
		return nil, fmt.Errorf("unsupported SFTP auth mode %q", s.cfg.AuthMode)
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, sftpHandshakeTimeout)
	defer dialCancel()

	rawConn, err := dialGuardedTCP(dialCtx, s.cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("sftp dial: %w", err)
	}

	// Watchdog: tear down rawConn immediately if either handshake timeout or
	// caller ctx fires so ssh.NewClientConn / sftp calls can never hang for hours.
	hsDone := make(chan struct{})
	go func() {
		select {
		case <-dialCtx.Done():
			_ = rawConn.Close()
		case <-hsDone:
		}
	}()

	sshCfg := &ssh.ClientConfig{
		User:              s.cfg.AccessKey,
		Auth:              authMethods,
		HostKeyCallback:   hkcb,
		HostKeyAlgorithms: modernSSHHostKeyAlgos,
		Timeout:           sftpHandshakeTimeout,
	}
	c, chans, reqs, err := ssh.NewClientConn(rawConn, s.cfg.Endpoint, sshCfg)
	close(hsDone)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("sftp ssh handshake: %w", err)
	}
	sshCli := ssh.NewClient(c, chans, reqs)

	// Operation-lifetime ctx watchdog.
	opDone := make(chan struct{})
	var stopOnce sync.Once
	stopWD := func() { stopOnce.Do(func() { close(opDone) }) }
	go func() {
		select {
		case <-ctx.Done():
			_ = sshCli.Close()
		case <-opDone:
		}
	}()

	sftpCli, err := sftp.NewClient(sshCli)
	if err != nil {
		stopWD()
		_ = sshCli.Close()
		return nil, fmt.Errorf("sftp subsystem: %w", err)
	}

	// Resolve and validate baseDir.
	baseDir := s.cfg.Bucket
	if !strings.HasPrefix(baseDir, "/") {
		wd, wdErr := sftpCli.Getwd()
		if wdErr != nil {
			stopWD()
			_ = sftpCli.Close()
			_ = sshCli.Close()
			return nil, fmt.Errorf("sftp getwd: %w", wdErr)
		}
		baseDir = path.Clean(path.Join(wd, baseDir))
	} else {
		baseDir = path.Clean(baseDir)
	}

	return &sftpSession{
		rawConn: rawConn,
		sshCli:  sshCli,
		client:  sftpCli,
		baseDir: baseDir,
		stopWD:  stopWD,
	}, nil
}

// resolveSafe joins baseDir + key lexically and verifies the path stays strictly
// inside baseDir.
func (sess *sftpSession) resolveSafe(key string) (string, error) {
	if err := ValidateKeyPath(key); err != nil {
		return "", err
	}
	full := path.Clean(path.Join(sess.baseDir, key))
	if sess.baseDir == "/" {
		if !strings.HasPrefix(full, "/") || full == "/" {
			return "", fmt.Errorf("%w: resolved outside root", ErrInvalidKey)
		}
		return full, nil
	}
	if full == sess.baseDir || !strings.HasPrefix(full, sess.baseDir+"/") {
		return "", fmt.Errorf("%w: path escapes base directory", ErrInvalidKey)
	}
	return full, nil
}

// ensureNoSymlinks walks every component below baseDir via Lstat and refuses
// any symlink component (preventing remote symlink escape on shared SFTP hosts).
func (sess *sftpSession) ensureNoSymlinks(relKey string, checkLeaf bool) error {
	segs := strings.Split(relKey, "/")
	limit := len(segs)
	if !checkLeaf {
		limit--
	}
	cur := sess.baseDir
	for i := 0; i < limit; i++ {
		cur = path.Join(cur, segs[i])
		info, err := sess.client.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("sftp lstat %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink refused at %s", ErrInvalidKey, segs[i])
		}
	}
	return nil
}

// verifyRealPathContained confirms via SFTP REALPATH that target resolves under
// the canonical real path of baseDir. When allowSelf is true (used for parent
// directory checks), target == baseDir itself is permitted.
func (sess *sftpSession) verifyRealPathContained(target string, allowSelf bool) error {
	realBase, err := sess.client.RealPath(sess.baseDir)
	if err != nil {
		return fmt.Errorf("sftp realpath base: %w", err)
	}
	realBase = path.Clean(realBase)
	realTarget, err := sess.client.RealPath(target)
	if err != nil {
		return fmt.Errorf("sftp realpath target: %w", err)
	}
	realTarget = path.Clean(realTarget)
	if realBase == "/" {
		if !strings.HasPrefix(realTarget, "/") || (!allowSelf && realTarget == "/") {
			return fmt.Errorf("%w: realpath escapes root", ErrInvalidKey)
		}
		return nil
	}
	if allowSelf && realTarget == realBase {
		return nil
	}
	if realTarget == realBase || !strings.HasPrefix(realTarget, realBase+"/") {
		return fmt.Errorf("%w: realpath escapes base directory", ErrInvalidKey)
	}
	return nil
}

// ensureParentDirsSafe walks every directory component of key below baseDir,
// refusing symlinks and non-directories BEFORE creating any missing child
// directory so a pre-existing symlink can never cause Mkdir outside baseDir.
func (s *sftpSession) ensureParentDirsSafe(key string) error {
	parts := strings.Split(key, "/")
	if len(parts) <= 1 {
		return s.verifyRealPathContained(s.baseDir, true)
	}
	cur := s.baseDir
	for _, seg := range parts[:len(parts)-1] {
		cur = path.Join(cur, seg)
		info, err := s.client.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if mkErr := s.client.Mkdir(cur); mkErr != nil {
					// Re-check in case of concurrent creation.
					if info2, lerr := s.client.Lstat(cur); lerr != nil {
						return fmt.Errorf("sftp mkdir %s: %w", cur, mkErr)
					} else {
						info = info2
					}
				} else {
					if err := s.verifyRealPathContained(cur, true); err != nil {
						return err
					}
					continue
				}
			} else {
				return fmt.Errorf("sftp lstat %s: %w", cur, err)
			}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink encountered along path", ErrInvalidKey)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: parent path component is not a directory", ErrInvalidKey)
		}
		if err := s.verifyRealPathContained(cur, true); err != nil {
			return err
		}
	}
	return nil
}

// removeTempBestEffort removes tmpPath on sess, falling back to a fresh
// short-lived session when the original connection was torn down by context
// cancellation or timeout.
func (s *SFTPStore) removeTempBestEffort(sess *sftpSession, tmpPath string) {
	if err := sess.client.Remove(tmpPath); err == nil || errors.Is(err, os.ErrNotExist) {
		return
	}
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fresh, err := s.openSession(cctx)
	if err != nil {
		s.logger.Warn("sftp temp cleanup session failed", "path", tmpPath, "err", err)
		return
	}
	defer func() { _ = fresh.Close() }()
	if rerr := fresh.client.Remove(tmpPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		s.logger.Warn("sftp temp cleanup remove failed", "path", tmpPath, "err", rerr)
	}
}

// Put implements Backend with temp-file streaming + atomic PosixRename.
func (s *SFTPStore) Put(ctx context.Context, key string, r io.Reader, _ int64) error {
	if err := ValidateKeyPath(key); err != nil {
		return err
	}
	if err := s.acquire(ctx); err != nil {
		return err
	}
	defer s.release()

	sess, err := s.openSession(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sess.Close() }()

	target, err := sess.resolveSafe(key)
	if err != nil {
		return err
	}
	if err := sess.ensureParentDirsSafe(key); err != nil {
		return err
	}
	parent := path.Dir(target)
	if err := sess.ensureNoSymlinks(key, false); err != nil {
		return err
	}
	if err := sess.verifyRealPathContained(parent, true); err != nil {
		return err
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := path.Join(parent, sftpTempPrefix+hex.EncodeToString(rnd[:]))

	f, err := sess.client.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("sftp create temp: %w", err)
	}
	cleanupTmp := func() {
		s.removeTempBestEffort(sess, tmpPath)
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		cleanupTmp()
		return fmt.Errorf("sftp write: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanupTmp()
		return fmt.Errorf("sftp close temp: %w", err)
	}

	// Refuse writing through a symlink or over a directory.
	targetExists := false
	if info, lerr := sess.client.Lstat(target); lerr == nil {
		if info.IsDir() {
			cleanupTmp()
			return fmt.Errorf("%w: target %s is a directory", ErrCollectionRefused, key)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			cleanupTmp()
			return fmt.Errorf("%w: target %s is a symlink", ErrInvalidKey, key)
		}
		targetExists = true
	}

	if err := sess.client.PosixRename(tmpPath, target); err != nil {
		// If the server explicitly advertises posix-rename@openssh.com, do NOT
		// remove an existing target on error — preserve the existing good copy.
		if _, hasPosix := sess.client.HasExtension("posix-rename@openssh.com"); hasPosix {
			cleanupTmp()
			return fmt.Errorf("sftp posix rename: %w", err)
		}
		// Server omits posix-rename extension: try plain Rename first.
		if rerr := sess.client.Rename(tmpPath, target); rerr != nil {
			if !targetExists {
				cleanupTmp()
				return fmt.Errorf("sftp rename: %w", rerr)
			}
			// Non-destructive replacement: stash existing target to a temp backup
			// path, move tmp into place, and only delete the backup once committed.
			// If moving tmp into place fails, restore the stashed backup.
			backupPath := path.Join(parent, sftpTempPrefix+"prev-"+hex.EncodeToString(rnd[:]))
			if berr := sess.client.Rename(target, backupPath); berr != nil {
				cleanupTmp()
				return fmt.Errorf("sftp rename (stash existing): %w", berr)
			}
			if rerr2 := sess.client.Rename(tmpPath, target); rerr2 != nil {
				_ = sess.client.Rename(backupPath, target)
				cleanupTmp()
				return fmt.Errorf("sftp rename (replace): %w", rerr2)
			}
			_ = sess.client.Remove(backupPath)
		}
	}
	return nil
}

// Get implements Backend with symlink-escape protection and streaming read.
func (s *SFTPStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ValidateKeyPath(key); err != nil {
		return nil, 0, err
	}
	if err := s.acquireRead(ctx); err != nil {
		return nil, 0, err
	}

	sess, err := s.openSession(ctx)
	if err != nil {
		s.releaseRead()
		return nil, 0, err
	}

	target, err := sess.resolveSafe(key)
	if err != nil {
		_ = sess.Close()
		s.releaseRead()
		return nil, 0, err
	}
	if err := sess.ensureNoSymlinks(key, true); err != nil {
		_ = sess.Close()
		s.releaseRead()
		return nil, 0, err
	}
	info, err := sess.client.Lstat(target)
	if err != nil {
		_ = sess.Close()
		s.releaseRead()
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, fmt.Errorf("%w: %s", errNotFound, key)
		}
		return nil, 0, fmt.Errorf("sftp stat: %w", err)
	}
	if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		_ = sess.Close()
		s.releaseRead()
		return nil, 0, fmt.Errorf("%w: %s is not a regular file", ErrInvalidKey, key)
	}
	if err := sess.verifyRealPathContained(target, false); err != nil {
		_ = sess.Close()
		s.releaseRead()
		return nil, 0, err
	}

	f, err := sess.client.Open(target)
	if err != nil {
		_ = sess.Close()
		s.releaseRead()
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, fmt.Errorf("%w: %s", errNotFound, key)
		}
		return nil, 0, fmt.Errorf("sftp open: %w", err)
	}

	return &sftpReadCloser{
		file:    f,
		sess:    sess,
		release: s.releaseRead,
	}, info.Size(), nil
}

type sftpReadCloser struct {
	file    *sftp.File
	sess    *sftpSession
	release func()
	once    sync.Once
}

func (r *sftpReadCloser) Read(p []byte) (int, error) { return r.file.Read(p) }

func (r *sftpReadCloser) Close() error {
	var err error
	r.once.Do(func() {
		fErr := r.file.Close()
		sErr := r.sess.Close()
		r.release()
		err = errors.Join(fErr, sErr)
	})
	return err
}

// Delete implements Backend. Enforces managed-key allowlist and refuses directories.
func (s *SFTPStore) Delete(ctx context.Context, key string) error {
	if err := ValidateKeyPath(key); err != nil {
		return err
	}
	if err := ValidateManagedKey(s.cfg.Prefix, key); err != nil {
		return err
	}
	if err := s.acquire(ctx); err != nil {
		return err
	}
	defer s.release()

	sess, err := s.openSession(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sess.Close() }()

	target, err := sess.resolveSafe(key)
	if err != nil {
		return err
	}
	if err := sess.ensureNoSymlinks(key, false); err != nil {
		return err
	}
	info, err := sess.client.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("sftp lstat delete target: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: %s", ErrCollectionRefused, key)
	}
	if err := sess.client.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("sftp remove: %w", err)
	}
	return nil
}

// List implements Backend. Returns normalized keys isomorphic with BackupKey /
// ManifestKey (including Config.Prefix) with strict depth, count and time caps.
func (s *SFTPStore) List(ctx context.Context, prefix string) ([]Object, error) {
	if strings.ContainsAny(prefix, "\x00\r\n\\") || hasTraversalSegment(prefix) {
		return nil, fmt.Errorf("%w: invalid list prefix", ErrInvalidKey)
	}
	listCtx, cancel := context.WithTimeout(ctx, hierMaxListDuration)
	defer cancel()

	if err := s.acquire(listCtx); err != nil {
		return nil, err
	}
	defer s.release()

	sess, err := s.openSession(listCtx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sess.Close() }()

	cleanPrefix := strings.TrimPrefix(prefix, "/")
	startRel := strings.TrimRight(cleanPrefix, "/")
	startDir := sess.baseDir
	if startRel != "" {
		startDir = path.Clean(path.Join(sess.baseDir, startRel))
	}
	if _, err := sess.client.Lstat(startDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Object{}, nil
		}
		return nil, fmt.Errorf("sftp stat list root: %w", err)
	}

	type dirItem struct {
		absPath string
		relPath string
		depth   int
	}
	queue := []dirItem{{absPath: startDir, relPath: startRel, depth: 0}}
	out := []Object{}

	for len(queue) > 0 {
		if err := listCtx.Err(); err != nil {
			return nil, fmt.Errorf("sftp list aborted: %w", err)
		}
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > hierMaxListDepth {
			return nil, fmt.Errorf("sftp list exceeded maximum directory depth (%d)", hierMaxListDepth)
		}

		entries, err := sess.client.ReadDir(cur.absPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("sftp readdir %s: %w", cur.absPath, err)
		}
		for _, e := range entries {
			name := e.Name()
			if name == "." || name == ".." || strings.HasPrefix(name, sftpTempPrefix) {
				continue
			}
			// Never follow symlinks during listing (prevents directory cycles and escape).
			if e.Mode()&os.ModeSymlink != 0 {
				continue
			}
			childAbs := path.Join(cur.absPath, name)
			childRel := name
			if cur.relPath != "" {
				childRel = cur.relPath + "/" + name
			}
			if e.IsDir() {
				if cur.depth+1 > hierMaxListDepth {
					return nil, fmt.Errorf("sftp list exceeded maximum directory depth (%d)", hierMaxListDepth)
				}
				queue = append(queue, dirItem{absPath: childAbs, relPath: childRel, depth: cur.depth + 1})
				continue
			}
			if !e.Mode().IsRegular() {
				continue
			}
			if cleanPrefix != "" && !strings.HasPrefix(childRel, cleanPrefix) {
				continue
			}
			if len(out) >= hierMaxListObjects {
				return nil, fmt.Errorf("sftp list exceeded maximum object limit (%d)", hierMaxListObjects)
			}
			out = append(out, Object{
				Key:          childRel,
				Size:         e.Size(),
				LastModified: e.ModTime().UTC(),
			})
		}
	}
	return out, nil
}

// Presign implements Backend — SFTP cannot issue credential-free presigned URLs.
func (s *SFTPStore) Presign(_ context.Context, _ string, _ time.Duration) (string, error) {
	return "", ErrPresignUnsupported
}

// DiagnosticTest executes the canary write/read/delete cycle and removes the
// empty diagnostic/<hex> directory so repeated tests do not accumulate dirs.
func (s *SFTPStore) DiagnosticTest(ctx context.Context) error {
	return runDiagnosticTest(ctx, s, s.cfg, func(dctx context.Context, key string) {
		if err := s.acquire(dctx); err != nil {
			return
		}
		defer s.release()
		sess, err := s.openSession(dctx)
		if err != nil {
			return
		}
		defer func() { _ = sess.Close() }()
		if target, rerr := sess.resolveSafe(key); rerr == nil {
			_ = sess.client.RemoveDirectory(path.Dir(target))
		}
	})
}

// Verify compile-time interface compliance.
var (
	_ Backend          = (*SFTPStore)(nil)
	_ DiagnosticTester = (*SFTPStore)(nil)
	_ io.Closer        = (*SFTPStore)(nil)
)
