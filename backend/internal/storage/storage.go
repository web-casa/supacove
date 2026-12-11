// Package storage implements the BYOS remote-storage layer (dev-plan
// Phase 3, protocol C): S3-compatible backends (AWS S3, Cloudflare R2,
// Backblaze B2), SFTP (SSH), and WebDAV (RFC 4918), all sharing explicit
// write/read-back integrity verification, key safety checks and pagination.
//
// Design notes:
//   - S3 multipart upload is implemented directly on the S3 API so that abort
//     on failure is explicit (protocol C: "multipart 遗留 abort").
//   - SFTP and WebDAV use temp-file + atomic rename/MOVE semantics where
//     supported, enforce strict object-key and non-collection guards on DELETE,
//     and bind all network dials to netguard.DialControl (with Proxy: nil).
//   - Verification is a full streamed read-back (protocol C.1): remote ETags
//     or size headers are never treated as content hashes.
//   - The interface is deliberately small so tests can fake it.
package storage

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/web-casa/supacove/backend/internal/netguard"
)

// Platforms with configuration presets.
const (
	PlatformS3     = "s3"
	PlatformR2     = "r2"
	PlatformB2     = "b2"
	PlatformSFTP   = "sftp"
	PlatformWebDAV = "webdav"
)

// Auth modes for non-S3 storage platforms.
const (
	AuthModePassword   = "password"
	AuthModePrivateKey = "private_key"
	AuthModeBasic      = "basic"
)

var Platforms = map[string]bool{
	PlatformS3:     true,
	PlatformR2:     true,
	PlatformB2:     true,
	PlatformSFTP:   true,
	PlatformWebDAV: true,
}

// Sentinel errors shared across storage backends and API handlers.
var (
	// ErrDiagnosticFailed wraps every failure emitted by DiagnosticTest so API
	// handlers map it to 422 diagnostic_test_failed via errors.Is instead of
	// fragile substring checks.
	ErrDiagnosticFailed = errors.New("diagnostic test failed")
	// ErrPresignUnsupported is returned by platforms (SFTP, WebDAV) that cannot
	// issue credential-free presigned URLs; callers stream via SupaCove instead.
	ErrPresignUnsupported = errors.New("presigned download URLs are not supported by this storage platform")
	// ErrCollectionRefused is returned when DELETE targets a directory/collection
	// (preventing RFC 4918 recursive collection deletion or SFTP directory removal).
	ErrCollectionRefused = errors.New("refusing to delete a directory or collection")
	// ErrInvalidKey is returned when an object key fails path safety checks.
	ErrInvalidKey = errors.New("invalid storage object key")
)

// Config is the validated, credential-carrying configuration for one
// destination. SecretKey and Passphrase must never be logged.
type Config struct {
	Platform  string
	Endpoint  string // S3: optional http(s)://host[:port]; R2/B2: required; SFTP: host[:port]; WebDAV: http(s)://host[:port][/base]
	Region    string
	Bucket    string // S3/R2/B2: bucket name; SFTP: remote base dir (e.g. /backups); WebDAV: remote subdir (e.g. / or supacove)
	Prefix    string // normalized with a trailing slash; may be empty
	AccessKey string // S3/R2/B2: access key ID; SFTP/WebDAV: username
	SecretKey string // S3/R2/B2: secret key; SFTP: password or OpenSSH PEM private key; WebDAV: password

	// SFTP / WebDAV extensions (empty/false for S3/R2/B2).
	AuthMode            string // sftp: "password" | "private_key"; webdav: "basic"
	HostKey             string // sftp: "SHA256:<base64>" fingerprint or OpenSSH public key line
	Passphrase          string // sftp: optional private key passphrase (stored inside encrypted secret envelope)
	InsecureSkipHostKey bool   // sftp: explicit opt-in to skip host key check (default false = fail-closed)
}

var (
	bucketRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixRe     = regexp.MustCompile(`^[A-Za-z0-9/_.\-]*$`)
	managedKeyRe = regexp.MustCompile(`^(backups/[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.(dump\.age|dir\.tar\.age|globals\.sql\.age|manifest\.json)|diagnostic/[0-9a-f]{16}/canary\.txt)$`)
)

func validateEndpoint(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("endpoint must be a valid http(s)://host[:port] URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("endpoint scheme must be http or https")
	}
	if u.User != nil {
		return "", errors.New("endpoint must not contain credentials")
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("endpoint must not contain a path, query, or fragment")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("endpoint is missing a host")
	}
	if p := u.Port(); p != "" {
		n, perr := strconv.Atoi(p)
		if perr != nil || n < 1 || n > 65535 {
			return "", errors.New("endpoint port must be between 1 and 65535")
		}
	}
	if err := netguard.CheckHost(host); err != nil {
		return "", err
	}
	return trimmed, nil
}

// validateWebDAVEndpoint validates an HTTP(S) WebDAV base URL, permitting an
// optional normalized path (such as Nextcloud's /remote.php/dav/files/user)
// while rejecting credentials, query strings, fragments, and path traversal.
func validateWebDAVEndpoint(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("WebDAV endpoint must be a valid http(s):// URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("WebDAV endpoint scheme must be http or https")
	}
	if u.User != nil {
		return "", errors.New("WebDAV endpoint must not contain embedded credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("WebDAV endpoint must not contain a query or fragment")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("WebDAV endpoint is missing a host")
	}
	if p := u.Port(); p != "" {
		n, perr := strconv.Atoi(p)
		if perr != nil || n < 1 || n > 65535 {
			return "", errors.New("WebDAV endpoint port must be between 1 and 65535")
		}
	}
	if err := netguard.CheckHost(host); err != nil {
		return "", err
	}
	if u.Path != "" {
		if strings.ContainsAny(u.Path, "\x00\r\n") || hasTraversalSegment(u.Path) {
			return "", errors.New("WebDAV endpoint path must not contain '..' or control characters")
		}
		cleanPath := path.Clean("/" + u.Path)
		if cleanPath == "/" {
			u.Path = ""
		} else {
			u.Path = cleanPath
		}
	}
	u.RawPath = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// NormalizeSFTPEndpoint validates and normalizes an SFTP endpoint into
// "host:port" (accepting "host", "host:port", "[ipv6]:port", or
// "sftp://host[:port]") and checks the host against netguard.
func NormalizeSFTPEndpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("SFTP endpoint is required (host[:port])")
	}
	if strings.ContainsAny(s, "\x00\r\n ") {
		return "", errors.New("SFTP endpoint must not contain spaces or control characters")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || strings.ToLower(u.Scheme) != "sftp" {
			return "", errors.New("SFTP endpoint must be host[:port] or sftp://host[:port]")
		}
		if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return "", errors.New("SFTP endpoint must contain only host and optional port")
		}
		s = u.Host
	}
	if strings.ContainsAny(s, "/?#@") {
		return "", errors.New("SFTP endpoint must contain only host and optional port")
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		// Bare hostname or bracketless IPv6 without port.
		host = strings.Trim(s, "[]")
		port = "22"
	}
	if host == "" {
		return "", errors.New("SFTP endpoint is missing a host")
	}
	n, perr := strconv.Atoi(port)
	if perr != nil || n < 1 || n > 65535 {
		return "", errors.New("SFTP port must be between 1 and 65535")
	}
	if err := netguard.CheckHost(host); err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(n)), nil
}

// validateHostKey validates a pinned SSH host key specification: either a
// SHA256:<base64> fingerprint or an OpenSSH authorized_keys public key line.
func validateHostKey(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("SSH host key fingerprint is required unless insecureSkipHostKey is enabled")
	}
	if len(s) > 4096 {
		return "", errors.New("SSH host key is too long")
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return "", errors.New("SSH host key must be a single line")
	}
	if strings.HasPrefix(s, "SHA256:") {
		b64 := strings.TrimPrefix(s, "SHA256:")
		// Standard ssh.FingerprintSHA256 uses RawStdEncoding (43 chars for 32-byte SHA-256).
		dec, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(b64, "="))
		if err != nil || len(dec) != 32 {
			return "", errors.New("SSH host key SHA256 fingerprint is malformed")
		}
		return "SHA256:" + base64.RawStdEncoding.EncodeToString(dec), nil
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(s)); err != nil {
		return "", errors.New("SSH host key must be a SHA256:... fingerprint or OpenSSH public key line")
	}
	return s, nil
}

func hasTraversalSegment(p string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func validateRemoteDir(raw string, allowRootSlash bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("remote base path is required")
	}
	if len(s) > 512 {
		return "", errors.New("remote base path is too long")
	}
	if strings.ContainsAny(s, "\x00\r\n\\") || hasTraversalSegment(s) {
		return "", errors.New("remote base path must not contain '..', backslashes, or control characters")
	}
	if s == "/" {
		if allowRootSlash {
			return "/", nil
		}
		return "", errors.New("remote base path cannot be '/'")
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || hasTraversalSegment(cleaned) {
		return "", errors.New("remote base path is invalid")
	}
	return strings.TrimRight(cleaned, "/"), nil
}

// ValidateKeyPath enforces baseline path safety on every storage object key
// (no empty key, no traversal, no leading/trailing slash, no control chars).
func ValidateKeyPath(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty key", ErrInvalidKey)
	}
	if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return fmt.Errorf("%w: key must not start or end with '/'", ErrInvalidKey)
	}
	if strings.ContainsAny(key, "\x00\r\n\\") {
		return fmt.Errorf("%w: key contains forbidden characters", ErrInvalidKey)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: key contains empty or traversal segment", ErrInvalidKey)
		}
	}
	return nil
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// ValidateManagedKey strictly verifies that key belongs to SupaCove's managed
// namespaces (backups/<id>.(dump.age|manifest.json) or diagnostic/<hex>/canary.txt)
// under prefix. Used before destructive DELETE calls on hierarchical backends
// (SFTP/WebDAV) and in retention cleanup to prevent touching foreign files or
// collections. Legacy S3 prefixes (e.g. "team//prod/" or "team/./prod/") stay
// readable/deletable because the strict regex checks the relative suffix after
// stripping prefix, while SFTP/WebDAV additionally enforce ValidateKeyPath.
func ValidateManagedKey(prefix, key string) error {
	if key == "" || strings.ContainsAny(key, "\\\x00\r\n") || hasControlChars(key) || hasTraversalSegment(key) {
		return fmt.Errorf("%w: key %q contains invalid characters or traversal", ErrInvalidKey, key)
	}
	rel := key
	if prefix != "" {
		if !strings.HasPrefix(key, prefix) {
			return fmt.Errorf("%w: key %q does not match destination prefix %q", ErrInvalidKey, key, prefix)
		}
		rel = strings.TrimPrefix(key, prefix)
	}
	if !managedKeyRe.MatchString(rel) {
		return fmt.Errorf("%w: key %q is outside managed backup/diagnostic namespaces", ErrInvalidKey, key)
	}
	return nil
}

// Validate normalizes and validates the configuration.
func (c *Config) Validate() error {
	if !Platforms[c.Platform] {
		return fmt.Errorf("platform must be one of s3, r2, b2, sftp, webdav")
	}
	if strings.ContainsAny(c.Prefix, "\x00\r\n") || hasTraversalSegment(c.Prefix) {
		return errors.New("prefix must not contain NUL, control characters, or '..'")
	}
	if c.Prefix != "" && !prefixRe.MatchString(c.Prefix) {
		return errors.New("prefix may contain letters, digits, slash, dot, underscore, dash only")
	}
	c.Prefix = strings.Trim(c.Prefix, "/")
	if c.Prefix != "" {
		c.Prefix += "/"
	}

	switch c.Platform {
	case PlatformS3, PlatformR2, PlatformB2:
		return c.validateS3()
	case PlatformSFTP:
		return c.validateSFTP()
	case PlatformWebDAV:
		return c.validateWebDAV()
	default:
		return fmt.Errorf("unsupported platform %q", c.Platform)
	}
}

func (c *Config) validateS3() error {
	if !bucketRe.MatchString(c.Bucket) {
		return errors.New("bucket name is not a valid S3 bucket name (3-63 chars, lowercase letters/digits/dot/dash)")
	}
	if c.Platform == PlatformR2 || c.Platform == PlatformB2 {
		if strings.TrimSpace(c.Endpoint) == "" {
			return errors.New("endpoint is required for r2/b2 (https://host[:port])")
		}
		norm, err := validateEndpoint(c.Endpoint)
		if err != nil {
			return err
		}
		c.Endpoint = norm
	} else if c.Endpoint != "" {
		norm, err := validateEndpoint(c.Endpoint)
		if err != nil {
			return err
		}
		c.Endpoint = norm
	}
	switch {
	case c.Platform == PlatformR2:
		if c.Region == "" {
			c.Region = "auto"
		}
	case c.Platform == PlatformS3 && c.Region == "":
		c.Region = "us-east-1"
	case c.Platform == PlatformB2 && c.Region == "":
		return errors.New("region is required for b2 (see the B2 S3 endpoint's region)")
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return errors.New("access key and secret key are required")
	}
	c.AuthMode = ""
	c.HostKey = ""
	c.Passphrase = ""
	c.InsecureSkipHostKey = false
	return nil
}

func (c *Config) validateSFTP() error {
	normEP, err := NormalizeSFTPEndpoint(c.Endpoint)
	if err != nil {
		return err
	}
	c.Endpoint = normEP
	dir, err := validateRemoteDir(c.Bucket, true)
	if err != nil {
		return fmt.Errorf("SFTP remote path: %w", err)
	}
	c.Bucket = dir
	c.Region = ""
	c.AccessKey = strings.TrimSpace(c.AccessKey)
	if c.AccessKey == "" || strings.ContainsAny(c.AccessKey, "\x00\r\n") {
		return errors.New("SFTP username is required")
	}
	if c.AuthMode == "" {
		c.AuthMode = AuthModePassword
	}
	switch c.AuthMode {
	case AuthModePassword:
		if c.SecretKey == "" {
			return errors.New("SFTP password is required")
		}
	case AuthModePrivateKey:
		if strings.TrimSpace(c.SecretKey) == "" {
			return errors.New("SFTP private key is required")
		}
		if _, err := parseSSHSigner(c.SecretKey, c.Passphrase); err != nil {
			return fmt.Errorf("invalid SFTP private key: %w", err)
		}
	default:
		return errors.New("SFTP authMode must be password or private_key")
	}
	if strings.TrimSpace(c.HostKey) != "" {
		hk, err := validateHostKey(c.HostKey)
		if err != nil {
			return err
		}
		c.HostKey = hk
		// When a pinned host key is supplied, always enforce it.
		c.InsecureSkipHostKey = false
	} else if !c.InsecureSkipHostKey {
		return errors.New("SSH host key fingerprint is required (use SFTP probe or explicitly enable insecureSkipHostKey)")
	}
	return nil
}

func (c *Config) validateWebDAV() error {
	if strings.TrimSpace(c.Endpoint) == "" {
		return errors.New("WebDAV endpoint URL is required (https://host[:port][/path])")
	}
	normEP, err := validateWebDAVEndpoint(c.Endpoint)
	if err != nil {
		return err
	}
	c.Endpoint = normEP
	dir, err := validateRemoteDir(c.Bucket, true)
	if err != nil {
		return fmt.Errorf("WebDAV remote directory: %w", err)
	}
	c.Bucket = dir
	c.Region = ""
	c.HostKey = ""
	c.Passphrase = ""
	c.InsecureSkipHostKey = false
	if c.AuthMode == "" {
		c.AuthMode = AuthModeBasic
	}
	if c.AuthMode != AuthModeBasic {
		return errors.New("WebDAV authMode must be basic")
	}
	if strings.TrimSpace(c.AccessKey) == "" || c.SecretKey == "" {
		return errors.New("WebDAV username and password are required")
	}
	if strings.ContainsAny(c.AccessKey, "\x00\r\n:") {
		return errors.New("WebDAV username must not contain ':' or control characters")
	}
	return nil
}

// Object is one remote object from a listing.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// Backend is the storage surface the backup pipeline uses. Fakes implement
// it for pipeline tests.
//
// List contract: List(ctx, prefix) MUST return Object.Key values isomorphic
// with Config.BackupKey / Config.ManifestKey (i.e. INCLUDING Config.Prefix,
// never stripped of prefix) and only objects whose key starts with prefix.
type Backend interface {
	// Put uploads r (size may be -1 if unknown) as key. Multipart or temp+rename
	// is used automatically for large payloads and cleaned up on failure.
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// Get returns a reader over the object content plus its size (-1 if unknown).
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
	// Delete removes one object. Deleting an absent key is not an error.
	// Deleting a directory/collection is refused with ErrCollectionRefused.
	Delete(ctx context.Context, key string) error
	// List returns every object under prefix (paginated/walked internally).
	List(ctx context.Context, prefix string) ([]Object, error)
	// Presign returns a short-lived GET URL for the key, or
	// ErrPresignUnsupported on platforms without presigned URLs.
	Presign(ctx context.Context, key string, ttl time.Duration) (string, error)
	// Prefix returns the normalized prefix all keys live under.
	Prefix() string
}

// DiagnosticTester is implemented by all real storage backends (S3, SFTP, WebDAV).
type DiagnosticTester interface {
	DiagnosticTest(ctx context.Context) error
}

// NewBackend validates cfg and constructs the storage Backend matching
// cfg.Platform (s3, r2, b2, sftp, webdav).
func NewBackend(ctx context.Context, cfg Config, logger *slog.Logger) (Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	switch cfg.Platform {
	case PlatformS3, PlatformR2, PlatformB2:
		return New(ctx, cfg, logger)
	case PlatformSFTP:
		return NewSFTP(ctx, cfg, logger)
	case PlatformWebDAV:
		return NewWebDAV(ctx, cfg, logger)
	default:
		return nil, fmt.Errorf("unsupported platform %q", cfg.Platform)
	}
}

// ArchiveFormat constants identify the ciphertext payload layout stored on disk
// and in remote destinations.
const (
	ArchiveFormatCustom       = "custom"
	ArchiveFormatDirectoryTar = "directory_tar"
)

// BackupKey is the default custom-format ciphertext object key for a job.
func (c Config) BackupKey(backupUUID string) string {
	return c.BackupKeyForFormat(backupUUID, ArchiveFormatCustom)
}

// BackupKeyForFormat returns the ciphertext object key matching archiveFormat
// ("custom" -> .dump.age, "directory_tar" -> .dir.tar.age).
func (c Config) BackupKeyForFormat(backupUUID, archiveFormat string) string {
	if archiveFormat == ArchiveFormatDirectoryTar {
		return fmt.Sprintf("%sbackups/%s.dir.tar.age", c.Prefix, backupUUID)
	}
	return fmt.Sprintf("%sbackups/%s.dump.age", c.Prefix, backupUUID)
}

// GlobalsKey is the optional companion cluster globals ciphertext object key
// (pg_dumpall --globals-only encrypted with age).
func (c Config) GlobalsKey(backupUUID string) string {
	return fmt.Sprintf("%sbackups/%s.globals.sql.age", c.Prefix, backupUUID)
}

// ManifestKey is the manifest object key for a job (the REMOTE COMMIT MARK,
// protocol C: publishing it makes the backup remotely available).
func (c Config) ManifestKey(backupUUID string) string {
	return fmt.Sprintf("%sbackups/%s.manifest.json", c.Prefix, backupUUID)
}

// DiagnosticKey returns a unique canary key under the diagnostic namespace,
// which is separate from the backup namespace (dev-plan Phase 3 task 2).
func (c Config) DiagnosticKey() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%sdiagnostic/%s/canary.txt", c.Prefix, hex.EncodeToString(b))
}

// runDiagnosticTest executes the uniform canary write → read-back → delete
// cycle across S3, SFTP, and WebDAV, guaranteeing cleanup on every exit path
// and wrapping every failure with ErrDiagnosticFailed.
func runDiagnosticTest(ctx context.Context, b Backend, cfg Config, extraCleanup func(ctx context.Context, key string)) (result error) {
	key := cfg.DiagnosticKey()
	body := fmt.Sprintf("supacove diagnostic %d", time.Now().UnixNano())
	if err := b.Put(ctx, key, strings.NewReader(body), int64(len(body))); err != nil {
		return fmt.Errorf("%w: diagnostic write: %w", ErrDiagnosticFailed, err)
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if derr := b.Delete(dctx, key); derr != nil {
			if result == nil {
				result = fmt.Errorf("%w: diagnostic cleanup: could not delete canary %s: %w", ErrDiagnosticFailed, key, derr)
			} else {
				result = fmt.Errorf("%w; ALSO failed to clean up canary %s: %w", result, key, derr)
			}
		} else if extraCleanup != nil {
			extraCleanup(dctx, key)
		}
	}()
	rc, size, err := b.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("%w: diagnostic read: %w", ErrDiagnosticFailed, err)
	}
	got, err := io.ReadAll(io.LimitReader(rc, int64(len(body))+1))
	_ = rc.Close()
	if err != nil {
		return fmt.Errorf("%w: read body: %w", ErrDiagnosticFailed, err)
	}
	if len(got) > len(body) {
		result = fmt.Errorf("%w: read response exceeded expected canary size (%d bytes)", ErrDiagnosticFailed, len(body))
		return result
	}
	if size >= 0 && int64(len(got)) != size {
		result = fmt.Errorf("%w: read size mismatch (%d vs %d)", ErrDiagnosticFailed, len(got), size)
		return result
	}
	if string(got) != body {
		result = fmt.Errorf("%w: read content mismatch", ErrDiagnosticFailed)
		return result
	}
	return nil
}
