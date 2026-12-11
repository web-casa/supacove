package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/web-casa/supacove/backend/internal/netguard"
)

const (
	webdavMaxConcurrency     = 4
	webdavMaxReadConcurrency = 8
	webdavMaxXMLBytes        = 16 << 20 // 16 MiB cap on PROPFIND XML responses
	webdavPropfindBody       = `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getcontentlength/><d:getlastmodified/></d:prop></d:propfind>`
	webdavTempPrefix         = ".supacove-tmp-"
)

// WebDAVStore implements Backend, DiagnosticTester, and io.Closer over
// RFC 4918 WebDAV using only the Go standard library (net/http + encoding/xml).
type WebDAVStore struct {
	cfg      Config
	baseURL  *url.URL // endpoint + bucket normalized
	basePath string   // decoded URL path prefix (with trailing slash when non-root)
	client   *http.Client
	logger   *slog.Logger
	sem      chan struct{} // write/delete/list concurrency
	readSem  chan struct{} // read/proxy-download concurrency (isolated from writes)
}

// newWebDAVHTTPClient returns an HTTP client bound to netguard.DialControl.
// Proxy MUST remain nil (preventing HTTP_PROXY SSRF bypass), DisableCompression
// MUST remain true (preserving raw ciphertext bytes for SHA-256 read-back), and
// redirects across origins or from HTTPS to HTTP are strictly refused so Basic
// Auth credentials can never leak.
func newWebDAVHTTPClient(baseOrigin *url.URL) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
				Control:   netguard.DialControl,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
			DisableCompression:    true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			// Never leak Basic Auth across origins or downgrade HTTPS -> HTTP.
			if !strings.EqualFold(req.URL.Scheme, baseOrigin.Scheme) ||
				!strings.EqualFold(req.URL.Host, baseOrigin.Host) {
				return errors.New("refusing cross-origin or scheme-changing WebDAV redirect")
			}
			if req.Response != nil && (req.Response.StatusCode == http.StatusTemporaryRedirect ||
				req.Response.StatusCode == http.StatusPermanentRedirect) {
				return nil
			}
			return http.ErrUseLastResponse
		},
	}
}

// NewWebDAV validates cfg and constructs a WebDAVStore.
func NewWebDAV(_ context.Context, cfg Config, logger *slog.Logger) (*WebDAVStore, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Platform != PlatformWebDAV {
		return nil, fmt.Errorf("NewWebDAV called with platform %q", cfg.Platform)
	}
	if logger == nil {
		logger = slog.Default()
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse WebDAV endpoint: %w", err)
	}
	combinedPath := strings.TrimRight(u.Path, "/")
	bucketClean := strings.Trim(cfg.Bucket, "/")
	if bucketClean != "" {
		combinedPath = combinedPath + "/" + bucketClean
	}
	if combinedPath == "" {
		combinedPath = "/"
	} else {
		combinedPath = path.Clean("/" + combinedPath)
	}
	baseURL := *u
	baseURL.Path = combinedPath
	baseURL.RawPath = ""

	bp := combinedPath
	if !strings.HasSuffix(bp, "/") {
		bp += "/"
	}

	return &WebDAVStore{
		cfg:      cfg,
		baseURL:  &baseURL,
		basePath: bp,
		client:   newWebDAVHTTPClient(&baseURL),
		logger:   logger,
		sem:      make(chan struct{}, webdavMaxConcurrency),
		readSem:  make(chan struct{}, webdavMaxReadConcurrency),
	}, nil
}

// Close releases idle HTTP connections.
func (w *WebDAVStore) Close() error {
	if tr, ok := w.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

// Prefix implements Backend.
func (w *WebDAVStore) Prefix() string { return w.cfg.Prefix }

func (w *WebDAVStore) acquire(ctx context.Context) error {
	select {
	case w.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *WebDAVStore) release() { <-w.sem }

func (w *WebDAVStore) acquireRead(ctx context.Context) error {
	select {
	case w.readSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *WebDAVStore) releaseRead() { <-w.readSem }

// objectURL builds an encoded URL under baseURL for relPath (without leading slash).
func (w *WebDAVStore) objectURL(relPath string, trailingSlash bool) string {
	u := *w.baseURL
	segs := []string{}
	for _, s := range strings.Split(strings.Trim(w.baseURL.Path, "/"), "/") {
		if s != "" {
			segs = append(segs, url.PathEscape(s))
		}
	}
	for _, s := range strings.Split(strings.Trim(relPath, "/"), "/") {
		if s != "" {
			segs = append(segs, url.PathEscape(s))
		}
	}
	escaped := "/" + strings.Join(segs, "/")
	if trailingSlash && !strings.HasSuffix(escaped, "/") {
		escaped += "/"
	}
	u.Path = ""
	u.RawPath = ""
	return fmt.Sprintf("%s://%s%s", u.Scheme, u.Host, escaped)
}

func (w *WebDAVStore) newReq(ctx context.Context, method, targetURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(w.cfg.AccessKey, w.cfg.SecretKey)
	return req, nil
}

// ensureDirs creates every parent collection along relDir via recursive MKCOL.
func (w *WebDAVStore) ensureDirs(ctx context.Context, relDir string) error {
	// Ensure base directory itself exists first (when non-root).
	if w.baseURL.Path != "/" {
		if err := w.mkcol(ctx, w.objectURL("", true)); err != nil {
			return err
		}
	}
	clean := strings.Trim(relDir, "/")
	if clean == "" || clean == "." {
		return nil
	}
	cur := ""
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		if err := w.mkcol(ctx, w.objectURL(cur, true)); err != nil {
			return err
		}
	}
	return nil
}

func (w *WebDAVStore) mkcol(ctx context.Context, dirURL string) error {
	req, err := w.newReq(ctx, "MKCOL", dirURL, nil)
	if err != nil {
		return err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("webdav MKCOL %s: %w", dirURL, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	_ = resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK, http.StatusNoContent,
		http.StatusMethodNotAllowed, // RFC 4918: collection already exists
		http.StatusMovedPermanently:
		return nil
	default:
		return fmt.Errorf("webdav MKCOL %s: status %d", dirURL, resp.StatusCode)
	}
}

// Put implements Backend via temp-file PUT + atomic MOVE (with safe fallback
// when a server disallows MOVE, still guarded by mandatory C.1 read-back).
func (w *WebDAVStore) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := ValidateKeyPath(key); err != nil {
		return err
	}
	if err := w.acquire(ctx); err != nil {
		return err
	}
	defer w.release()

	parent := path.Dir(key)
	if parent == "." {
		parent = ""
	}
	if err := w.ensureDirs(ctx, parent); err != nil {
		return err
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpName := webdavTempPrefix + hex.EncodeToString(rnd[:])
	tmpKey := tmpName
	if parent != "" {
		tmpKey = parent + "/" + tmpName
	}

	tmpURL := w.objectURL(tmpKey, false)
	finalURL := w.objectURL(key, false)

	// Buffer small readers? No — stream directly to keep memory O(1).
	putReq, err := w.newReq(ctx, http.MethodPut, tmpURL, r)
	if err != nil {
		return err
	}
	putReq.Header.Set("Content-Type", "application/octet-stream")
	if size >= 0 {
		putReq.ContentLength = size
	}
	putResp, err := w.client.Do(putReq)
	if err != nil {
		w.bestEffortDeleteRaw(tmpURL)
		return fmt.Errorf("webdav PUT: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(putResp.Body, 8192))
	_ = putResp.Body.Close()
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		w.bestEffortDeleteRaw(tmpURL)
		return fmt.Errorf("webdav PUT: status %d", putResp.StatusCode)
	}

	// Default to Overwrite: F so MOVE can NEVER silently replace an existing
	// WebDAV collection (RFC 4918 §9.9.3 mandates recursive deletion of a
	// destination collection when Overwrite: T). Only if the destination
	// already exists (412 Precondition Failed) and PROPFIND Depth: 0 positively
	// proves it is a regular non-collection file do we retry with Overwrite: T.
	sendMove := func(overwrite string) (int, error) {
		moveReq, merr := w.newReq(ctx, "MOVE", tmpURL, nil)
		if merr != nil {
			return 0, merr
		}
		moveReq.Header.Set("Destination", finalURL)
		moveReq.Header.Set("Overwrite", overwrite)
		moveResp, merr := w.client.Do(moveReq)
		if merr != nil {
			return 0, fmt.Errorf("webdav MOVE: %w", merr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(moveResp.Body, 8192))
		_ = moveResp.Body.Close()
		return moveResp.StatusCode, nil
	}

	status, err := sendMove("F")
	if err != nil {
		w.bestEffortDeleteRaw(tmpURL)
		return err
	}
	if status == http.StatusPreconditionFailed {
		exists, verr := w.verifyTargetIsRegularFile(ctx, key, finalURL)
		if verr != nil {
			w.bestEffortDeleteRaw(tmpURL)
			return verr
		}
		if exists {
			status, err = sendMove("T")
			if err != nil {
				w.bestEffortDeleteRaw(tmpURL)
				return err
			}
		} else {
			status, err = sendMove("F")
			if err != nil {
				w.bestEffortDeleteRaw(tmpURL)
				return err
			}
		}
	}
	switch status {
	case http.StatusCreated, http.StatusNoContent, http.StatusOK:
		return nil
	default:
		w.bestEffortDeleteRaw(tmpURL)
		return fmt.Errorf("webdav MOVE: status %d", status)
	}
}

func (w *WebDAVStore) bestEffortDeleteRaw(targetURL string) {
	dctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := w.newReq(dctx, http.MethodDelete, targetURL, nil)
	if err != nil {
		return
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

// Get implements Backend with streaming response body and raw bytes preserved.
func (w *WebDAVStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ValidateKeyPath(key); err != nil {
		return nil, 0, err
	}
	if err := w.acquireRead(ctx); err != nil {
		return nil, 0, err
	}
	req, err := w.newReq(ctx, http.MethodGet, w.objectURL(key, false), nil)
	if err != nil {
		w.releaseRead()
		return nil, 0, err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		w.releaseRead()
		return nil, 0, fmt.Errorf("webdav GET: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		w.releaseRead()
		return nil, 0, fmt.Errorf("%w: %s", errNotFound, key)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		w.releaseRead()
		return nil, 0, fmt.Errorf("webdav GET: status %d", resp.StatusCode)
	}
	return &releaseReadCloser{ReadCloser: resp.Body, release: w.releaseRead}, resp.ContentLength, nil
}

type releaseReadCloser struct {
	io.ReadCloser
	release func()
	closed  bool
}

func (r *releaseReadCloser) Close() error {
	err := r.ReadCloser.Close()
	if !r.closed {
		r.closed = true
		r.release()
	}
	return err
}

// verifyTargetIsRegularFile runs PROPFIND Depth: 0 on targetURL and requires
// positive proof (HTTP 200 propstat with <resourcetype> and no <collection/>)
// that the exact target key is a regular file. Returns exists=false on 404,
// ErrCollectionRefused on collections, and an error if resourcetype is absent.
func (w *WebDAVStore) verifyTargetIsRegularFile(ctx context.Context, key, targetURL string) (exists bool, err error) {
	items, status, perr := w.propfind(ctx, targetURL, "0")
	if perr != nil {
		if status == http.StatusNotFound {
			return false, nil
		}
		return false, fmt.Errorf("webdav pre-flight PROPFIND: %w", perr)
	}
	wantKey := strings.Trim(key, "/")
	matched := false
	for _, it := range items {
		rel, _, ok := w.hrefToKey(it.href)
		if !ok {
			continue
		}
		if strings.Trim(rel, "/") != wantKey {
			continue
		}
		matched = true
		if it.isDir {
			return true, fmt.Errorf("%w: %s", ErrCollectionRefused, key)
		}
		if !it.hasResourceType {
			return true, fmt.Errorf("%w: webdav server omitted resourcetype for %s", ErrCollectionRefused, key)
		}
	}
	if !matched {
		return true, fmt.Errorf("%w: webdav PROPFIND did not return exact target %s", ErrCollectionRefused, key)
	}
	return true, nil
}

// Delete implements Backend. Enforces managed-key allowlist AND requires
// positive PROPFIND Depth: 0 proof that the target is a regular file before
// issuing DELETE (RFC 4918 §9.6.1 mandates recursive deletion on collections).
func (w *WebDAVStore) Delete(ctx context.Context, key string) error {
	if err := ValidateKeyPath(key); err != nil {
		return err
	}
	if err := ValidateManagedKey(w.cfg.Prefix, key); err != nil {
		return err
	}
	if err := w.acquire(ctx); err != nil {
		return err
	}
	defer w.release()

	targetURL := w.objectURL(key, false)
	exists, err := w.verifyTargetIsRegularFile(ctx, key, targetURL)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	req, err := w.newReq(ctx, http.MethodDelete, targetURL, nil)
	if err != nil {
		return err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("webdav DELETE: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusAccepted, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("webdav DELETE: status %d", resp.StatusCode)
	}
}

type davEntry struct {
	href            string
	isDir           bool
	hasResourceType bool
	size            int64
	lastModified    time.Time
}

type davMultistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davProp struct {
	ResourceType  *davResourceType `xml:"resourcetype"`
	ContentLength string           `xml:"getcontentlength"`
	LastModified  string           `xml:"getlastmodified"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (w *WebDAVStore) propfind(ctx context.Context, targetURL, depth string) ([]davEntry, int, error) {
	req, err := w.newReq(ctx, "PROPFIND", targetURL, bytes.NewBufferString(webdavPropfindBody))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("webdav PROPFIND: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, resp.StatusCode, fmt.Errorf("%w: %s", errNotFound, targetURL)
	}
	if resp.StatusCode != http.StatusMultiStatus && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, resp.StatusCode, fmt.Errorf("webdav PROPFIND: status %d", resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, webdavMaxXMLBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("webdav PROPFIND read: %w", err)
	}
	if len(raw) > webdavMaxXMLBytes {
		return nil, resp.StatusCode, fmt.Errorf("webdav PROPFIND response exceeded %d bytes", webdavMaxXMLBytes)
	}

	var ms davMultistatus
	if err := xml.Unmarshal(raw, &ms); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("webdav PROPFIND xml: %w", err)
	}
	out := make([]davEntry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		var ent davEntry
		ent.href = strings.TrimSpace(r.Href)
		for _, ps := range r.Propstats {
			if ps.Status != "" && !strings.Contains(ps.Status, " 200 ") {
				continue
			}
			if ps.Prop.ResourceType != nil {
				ent.hasResourceType = true
				if ps.Prop.ResourceType.Collection != nil {
					ent.isDir = true
				}
			}
			if v := strings.TrimSpace(ps.Prop.ContentLength); v != "" {
				if n, perr := strconv.ParseInt(v, 10, 64); perr == nil && n >= 0 {
					ent.size = n
				}
			}
			if lm := strings.TrimSpace(ps.Prop.LastModified); lm != "" {
				if t, terr := http.ParseTime(lm); terr == nil {
					ent.lastModified = t.UTC()
				} else if t, terr := time.Parse(time.RFC3339, lm); terr == nil {
					ent.lastModified = t.UTC()
				}
			}
		}
		out = append(out, ent)
	}
	return out, resp.StatusCode, nil
}

// hrefToKey converts a PROPFIND <d:href> (absolute URL or root-relative path)
// into a normalized key relative to basePath (preserving Config.Prefix).
func (w *WebDAVStore) hrefToKey(rawHref string) (rel string, isSelf bool, ok bool) {
	p := rawHref
	if strings.Contains(rawHref, "://") {
		u, err := url.Parse(rawHref)
		if err != nil {
			return "", false, false
		}
		p = u.Path
	} else {
		if unesc, err := url.PathUnescape(rawHref); err == nil {
			p = unesc
		}
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	cleanNoTrail := strings.TrimRight(path.Clean(p), "/")
	baseNoTrail := strings.TrimRight(w.basePath, "/")
	if cleanNoTrail == baseNoTrail {
		return "", true, true
	}
	if !strings.HasPrefix(p, w.basePath) {
		return "", false, false
	}
	rel = strings.Trim(strings.TrimPrefix(p, w.basePath), "/")
	if rel == "" {
		return "", true, true
	}
	if hasTraversalSegment(rel) {
		return "", false, false
	}
	return rel, false, true
}

// List implements Backend using breadth-first PROPFIND Depth: 1 (compatible with
// Nextcloud, Nginx, Apache, Synology and Hetzner where Depth: infinity is
// blocked). Enforces strict depth, object count, and duration ceilings.
func (w *WebDAVStore) List(ctx context.Context, prefix string) ([]Object, error) {
	if strings.ContainsAny(prefix, "\x00\r\n\\") || hasTraversalSegment(prefix) {
		return nil, fmt.Errorf("%w: invalid list prefix", ErrInvalidKey)
	}
	listCtx, cancel := context.WithTimeout(ctx, hierMaxListDuration)
	defer cancel()

	if err := w.acquire(listCtx); err != nil {
		return nil, err
	}
	defer w.release()

	cleanPrefix := strings.TrimPrefix(prefix, "/")
	startRel := strings.TrimRight(cleanPrefix, "/")

	type dirItem struct {
		rel   string
		depth int
	}
	visited := map[string]bool{startRel: true}
	queue := []dirItem{{rel: startRel, depth: 0}}
	out := []Object{}

	for len(queue) > 0 {
		if err := listCtx.Err(); err != nil {
			return nil, fmt.Errorf("webdav list aborted: %w", err)
		}
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > hierMaxListDepth {
			return nil, fmt.Errorf("webdav list exceeded maximum directory depth (%d)", hierMaxListDepth)
		}

		entries, status, err := w.propfind(listCtx, w.objectURL(cur.rel, true), "1")
		if err != nil {
			if status == http.StatusNotFound {
				if cur.depth == 0 {
					return []Object{}, nil
				}
				continue
			}
			return nil, err
		}

		for _, e := range entries {
			rel, isSelf, ok := w.hrefToKey(e.href)
			if !ok || isSelf || rel == cur.rel {
				continue
			}
			baseName := path.Base(rel)
			if strings.HasPrefix(baseName, webdavTempPrefix) {
				continue
			}
			if e.isDir {
				if visited[rel] {
					continue
				}
				if cur.depth+1 > hierMaxListDepth {
					return nil, fmt.Errorf("webdav list exceeded maximum directory depth (%d)", hierMaxListDepth)
				}
				visited[rel] = true
				queue = append(queue, dirItem{rel: rel, depth: cur.depth + 1})
				continue
			}
			if cleanPrefix != "" && !strings.HasPrefix(rel, cleanPrefix) {
				continue
			}
			if len(out) >= hierMaxListObjects {
				return nil, fmt.Errorf("webdav list exceeded maximum object limit (%d)", hierMaxListObjects)
			}
			out = append(out, Object{
				Key:          rel,
				Size:         e.size,
				LastModified: e.lastModified,
			})
		}
	}
	return out, nil
}

// Presign implements Backend — WebDAV cannot issue credential-free presigned URLs.
func (w *WebDAVStore) Presign(_ context.Context, _ string, _ time.Duration) (string, error) {
	return "", ErrPresignUnsupported
}

// DiagnosticTest runs the canary write/read/delete cycle and cleans up the
// empty diagnostic/<hex>/ collection so repeated probes leave zero residue.
func (w *WebDAVStore) DiagnosticTest(ctx context.Context) error {
	return runDiagnosticTest(ctx, w, w.cfg, func(dctx context.Context, key string) {
		parent := path.Dir(key)
		relParent := strings.TrimPrefix(parent, w.cfg.Prefix)
		if strings.HasPrefix(relParent, "diagnostic/") && !strings.Contains(relParent, "..") {
			w.bestEffortDeleteRaw(w.objectURL(parent, true))
		}
	})
}

var (
	_ Backend          = (*WebDAVStore)(nil)
	_ DiagnosticTester = (*WebDAVStore)(nil)
	_ io.Closer        = (*WebDAVStore)(nil)
)
