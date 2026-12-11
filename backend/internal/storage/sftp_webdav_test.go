package storage

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type testSFTPServer struct {
	addr        string
	rootDir     string
	fingerprint string
	pubKeyLine  string
	closeFn     func()
}

func startTestSFTPServer(t *testing.T, wantUser, wantPass string, wantPubKey ssh.PublicKey) *testSFTPServer {
	t.Helper()
	rootDir := t.TempDir()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("signer from host key: %v", err)
	}

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if wantPass != "" && c.User() == wantUser && string(pass) == wantPass {
				return nil, nil
			}
			return nil, errors.New("bad password")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if wantPubKey != nil && c.User() == wantUser && bytes.Equal(key.Marshal(), wantPubKey.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("bad public key")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen sftp: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			nConn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer func() { _ = sc.Close() }()
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "only session")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func(in <-chan *ssh.Request) {
						for req := range in {
							ok := false
							if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
								ok = true
							}
							_ = req.Reply(ok, nil)
						}
					}(chReqs)
					srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(rootDir))
					if err != nil {
						_ = ch.Close()
						continue
					}
					_ = srv.Serve()
					_ = srv.Close()
				}
			}(nConn)
		}
	}()

	return &testSFTPServer{
		addr:        ln.Addr().String(),
		rootDir:     rootDir,
		fingerprint: ssh.FingerprintSHA256(hostSigner.PublicKey()),
		pubKeyLine:  strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))),
		closeFn: func() {
			_ = ln.Close()
			wg.Wait()
		},
	}
}

func generateTestEd25519Key(t *testing.T, passphrase string) (pemStr string, pub ssh.PublicKey) {
	t.Helper()
	pubRaw, privRaw, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen ed25519: %v", err)
	}
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(privRaw, "", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(privRaw, "")
	}
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pubRaw)
	if err != nil {
		t.Fatalf("ssh pub: %v", err)
	}
	return string(pem.EncodeToMemory(block)), sshPub
}

func TestSFTPEndToEndSecurityAndOperations(t *testing.T) {
	keyPEM, clientPub := generateTestEd25519Key(t, "key-pass-123")
	srv := startTestSFTPServer(t, "backupuser", "secret-pass", clientPub)
	defer srv.closeFn()

	ctx := context.Background()

	// 1. ProbeSFTPHostKey captures exact SHA-256 fingerprint without authenticating.
	probe, err := ProbeSFTPHostKey(ctx, srv.addr)
	if err != nil {
		t.Fatalf("ProbeSFTPHostKey: %v", err)
	}
	if probe.Fingerprint != srv.fingerprint {
		t.Fatalf("fingerprint = %q, want %q", probe.Fingerprint, srv.fingerprint)
	}

	// 2. Fail-closed when hostKey missing and insecureSkipHostKey is false.
	badNoHK := Config{
		Platform:  PlatformSFTP,
		Endpoint:  srv.addr,
		Bucket:    srv.rootDir,
		AccessKey: "backupuser",
		SecretKey: "secret-pass",
		AuthMode:  AuthModePassword,
	}
	if err := badNoHK.Validate(); err == nil {
		t.Fatal("expected Validate to fail when hostKey missing and insecureSkipHostKey=false")
	}

	// 3. Wrong pinned hostKey rejected at handshake (MITM blocked).
	wrongHKCfg := badNoHK
	wrongHKCfg.HostKey = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	wrongStore, err := NewBackend(ctx, wrongHKCfg, nil)
	if err != nil {
		t.Fatalf("NewBackend wrongHK: %v", err)
	}
	wrongDT, ok := wrongStore.(DiagnosticTester)
	if !ok {
		t.Fatal("wrongStore does not implement DiagnosticTester")
	}
	if err := wrongDT.DiagnosticTest(ctx); !errors.Is(err, ErrDiagnosticFailed) {
		t.Fatalf("expected ErrDiagnosticFailed on hostKey mismatch, got %v", err)
	}

	// 4. Explicit insecureSkipHostKey=true works (with password auth).
	skipCfg := badNoHK
	skipCfg.InsecureSkipHostKey = true
	skipStore, err := NewBackend(ctx, skipCfg, nil)
	if err != nil {
		t.Fatalf("NewBackend skipHK: %v", err)
	}
	skipDT, ok := skipStore.(DiagnosticTester)
	if !ok {
		t.Fatal("skipStore does not implement DiagnosticTester")
	}
	if err := skipDT.DiagnosticTest(ctx); err != nil {
		t.Fatalf("DiagnosticTest with skipHK: %v", err)
	}

	// 5. Full lifecycle with passphrase-protected Ed25519 private key + pinned hostKey + prefix.
	cfg := Config{
		Platform:   PlatformSFTP,
		Endpoint:   srv.addr,
		Bucket:     srv.rootDir,
		Prefix:     "prod",
		AccessKey:  "backupuser",
		SecretKey:  keyPEM,
		Passphrase: "key-pass-123",
		AuthMode:   AuthModePrivateKey,
		HostKey:    probe.Fingerprint,
	}
	b, err := NewBackend(ctx, cfg, nil)
	if err != nil {
		t.Fatalf("NewBackend key auth: %v", err)
	}
	sftpDT, ok := b.(DiagnosticTester)
	if !ok {
		t.Fatal("SFTP backend does not implement DiagnosticTester")
	}
	if err := sftpDT.DiagnosticTest(ctx); err != nil {
		t.Fatalf("DiagnosticTest key auth: %v", err)
	}

	// Verify DiagnosticTest left no empty diagnostic/<hex> directories behind.
	diagEntries, _ := os.ReadDir(filepath.Join(srv.rootDir, "prod", "diagnostic"))
	if len(diagEntries) != 0 {
		t.Fatalf("expected empty diagnostic dir after cleanup, found %d entries", len(diagEntries))
	}

	backupKey := "prod/backups/11111111-2222-3333-4444-555555555555.dump.age"
	manifestKey := "prod/backups/11111111-2222-3333-4444-555555555555.manifest.json"
	payload := "encrypted-pqc-ciphertext-payload"
	if err := b.Put(ctx, backupKey, strings.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put backup: %v", err)
	}
	if err := b.Put(ctx, manifestKey, strings.NewReader(`{"ok":true}`), 11); err != nil {
		t.Fatalf("Put manifest: %v", err)
	}

	rc, sz, err := b.Get(ctx, backupKey)
	if err != nil {
		t.Fatalf("Get backup: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != payload || sz != int64(len(payload)) {
		t.Fatalf("Get mismatch: got=%q sz=%d", string(got), sz)
	}

	// List must return keys isomorphic with BackupKey (including prefix "prod/").
	objs, err := b.List(ctx, "prod/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := map[string]bool{}
	for _, o := range objs {
		found[o.Key] = true
	}
	if !found[backupKey] || !found[manifestKey] {
		t.Fatalf("List missing expected prefixed keys: got %+v", objs)
	}

	// Presign must return ErrPresignUnsupported.
	if _, err := b.Presign(ctx, backupKey, time.Minute); !errors.Is(err, ErrPresignUnsupported) {
		t.Fatalf("Presign err = %v, want ErrPresignUnsupported", err)
	}

	// Symlink escape on Get must be refused.
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outsideFile, []byte("host-secret"), 0o600)
	symlinkKey := "prod/backups/99999999-2222-3333-4444-555555555555.dump.age"
	if err := os.Symlink(outsideFile, filepath.Join(srv.rootDir, symlinkKey)); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if _, _, err := b.Get(ctx, symlinkKey); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("expected symlink Get to fail with ErrInvalidKey, got %v", err)
	}

	// Unmanaged key Delete must be refused.
	if err := b.Delete(ctx, "prod/other/foreign.txt"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("expected unmanaged Delete to fail with ErrInvalidKey, got %v", err)
	}

	// Directory Delete must be refused with ErrCollectionRefused.
	dirKey := "prod/backups/22222222-2222-3333-4444-555555555555.dump.age"
	_ = os.MkdirAll(filepath.Join(srv.rootDir, dirKey), 0o700)
	if err := b.Delete(ctx, dirKey); !errors.Is(err, ErrCollectionRefused) {
		t.Fatalf("expected directory Delete to fail with ErrCollectionRefused, got %v", err)
	}

	// Normal Delete succeeds and is idempotent.
	if err := b.Delete(ctx, backupKey); err != nil {
		t.Fatalf("Delete backup: %v", err)
	}
	if err := b.Delete(ctx, backupKey); err != nil {
		t.Fatalf("idempotent Delete backup: %v", err)
	}
}

func startTestWebDAVServer(t *testing.T, baseMount, wantUser, wantPass string) (*httptest.Server, string, *int) {
	t.Helper()
	root := t.TempDir()
	var deleteHits int
	var mu sync.Mutex

	fsPath := func(urlPath string) (string, bool) {
		clean := path.Clean("/" + urlPath)
		if !strings.HasPrefix(clean, baseMount) {
			return "", false
		}
		rel := strings.TrimPrefix(clean, baseMount)
		rel = strings.TrimPrefix(rel, "/")
		full := filepath.Join(root, filepath.FromSlash(rel))
		return full, true
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != wantUser || p != wantPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="dav"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		target, valid := fsPath(r.URL.Path)
		if !valid {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		switch r.Method {
		case "MKCOL":
			if st, err := os.Stat(target); err == nil && st.IsDir() {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if err := os.MkdirAll(target, 0o700); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodPut:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := os.WriteFile(target, data, 0o600); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case "MOVE":
			destHeader := r.Header.Get("Destination")
			du, err := url.Parse(destHeader)
			if err != nil {
				http.Error(w, "bad dest", http.StatusBadRequest)
				return
			}
			destPath, ok := fsPath(du.Path)
			if !ok {
				http.Error(w, "bad dest path", http.StatusForbidden)
				return
			}
			_, existed := os.Stat(destPath)
			if err := os.Rename(target, destPath); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if existed == nil {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusCreated)
			}
		case http.MethodGet:
			data, err := os.ReadFile(target)
			if err != nil {
				if os.IsNotExist(err) {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodDelete:
			mu.Lock()
			deleteHits++
			mu.Unlock()
			if err := os.RemoveAll(target); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "PROPFIND":
			depth := r.Header.Get("Depth")
			st, err := os.Stat(target)
			if err != nil {
				if os.IsNotExist(err) {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			var buf bytes.Buffer
			buf.WriteString(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
			writeResp := func(href string, info os.FileInfo) {
				rt := ""
				if info.IsDir() {
					rt = "<d:collection/>"
					if !strings.HasSuffix(href, "/") {
						href += "/"
					}
				}
				fmt.Fprintf(&buf, `<d:response><d:href>%s</d:href><d:propstat><d:prop><d:resourcetype>%s</d:resourcetype><d:getcontentlength>%d</d:getcontentlength><d:getlastmodified>%s</d:getlastmodified></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`,
					href, rt, info.Size(), info.ModTime().UTC().Format(http.TimeFormat))
			}
			curHref := path.Clean("/" + r.URL.Path)
			writeResp(curHref, st)
			if depth == "1" && st.IsDir() {
				entries, _ := os.ReadDir(target)
				for _, e := range entries {
					info, ierr := e.Info()
					if ierr != nil {
						continue
					}
					writeResp(path.Join(curHref, e.Name()), info)
				}
			}
			buf.WriteString(`</d:multistatus>`)
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write(buf.Bytes())
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	return srv, root, &deleteHits
}

func TestWebDAVEndToEndSecurityAndCollectionGuard(t *testing.T) {
	const mount = "/remote.php/dav/files/alice"
	srv, rootDir, deleteHits := startTestWebDAVServer(t, mount, "alice", "app-pass-123")
	defer srv.Close()

	// Verify HTTP_PROXY env var cannot hijack WebDAV requests (Proxy: nil).
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	ctx := context.Background()
	cfg := Config{
		Platform:  PlatformWebDAV,
		Endpoint:  srv.URL + mount,
		Bucket:    "supacove-vault",
		Prefix:    "eu-prod",
		AccessKey: "alice",
		SecretKey: "app-pass-123",
		AuthMode:  AuthModeBasic,
	}
	b, err := NewBackend(ctx, cfg, nil)
	if err != nil {
		t.Fatalf("NewBackend webdav: %v", err)
	}
	sftpDT, ok := b.(DiagnosticTester)
	if !ok {
		t.Fatal("SFTP backend does not implement DiagnosticTester")
	}
	if err := sftpDT.DiagnosticTest(ctx); err != nil {
		t.Fatalf("WebDAV DiagnosticTest: %v", err)
	}

	backupKey := "eu-prod/backups/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.dump.age"
	manifestKey := "eu-prod/backups/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.manifest.json"
	body := "webdav-age-ciphertext"
	if err := b.Put(ctx, backupKey, strings.NewReader(body), int64(len(body))); err != nil {
		t.Fatalf("WebDAV Put: %v", err)
	}
	if err := b.Put(ctx, manifestKey, strings.NewReader(`{"v":1}`), 7); err != nil {
		t.Fatalf("WebDAV Put manifest: %v", err)
	}

	rc, sz, err := b.Get(ctx, backupKey)
	if err != nil {
		t.Fatalf("WebDAV Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != body || sz != int64(len(body)) {
		t.Fatalf("WebDAV Get mismatch: got=%q sz=%d", string(got), sz)
	}

	// List must return keys including prefix "eu-prod/".
	objs, err := b.List(ctx, "eu-prod/")
	if err != nil {
		t.Fatalf("WebDAV List: %v", err)
	}
	seen := map[string]bool{}
	for _, o := range objs {
		seen[o.Key] = true
	}
	if !seen[backupKey] || !seen[manifestKey] {
		t.Fatalf("WebDAV List missing prefixed keys: %+v", objs)
	}

	// Presign must return ErrPresignUnsupported.
	if _, err := b.Presign(ctx, backupKey, time.Minute); !errors.Is(err, ErrPresignUnsupported) {
		t.Fatalf("WebDAV Presign = %v, want ErrPresignUnsupported", err)
	}

	// P0-1 regression: WebDAV Delete MUST refuse collections BEFORE sending DELETE!
	collKey := "eu-prod/backups/cccccccc-bbbb-cccc-dddd-eeeeeeeeeeee.dump.age"
	_ = os.MkdirAll(filepath.Join(rootDir, "supacove-vault", collKey), 0o700)
	hitsBefore := *deleteHits
	if err := b.Delete(ctx, collKey); !errors.Is(err, ErrCollectionRefused) {
		t.Fatalf("expected ErrCollectionRefused for collection delete, got %v", err)
	}
	if *deleteHits != hitsBefore {
		t.Fatalf("DELETE HTTP request was sent to a collection! hits before=%d after=%d", hitsBefore, *deleteHits)
	}

	// Normal Delete succeeds & is idempotent.
	if err := b.Delete(ctx, backupKey); err != nil {
		t.Fatalf("WebDAV Delete: %v", err)
	}
	if err := b.Delete(ctx, backupKey); err != nil {
		t.Fatalf("WebDAV idempotent Delete: %v", err)
	}
}

func TestSFTPAndWebDAVSSRFRejection(t *testing.T) {
	badSFTP := []string{"169.254.169.254:22", "[fd00:ec2::254]:22", "metadata.google.internal:22"}
	for _, ep := range badSFTP {
		cfg := Config{
			Platform:            PlatformSFTP,
			Endpoint:            ep,
			Bucket:              "/backups",
			AccessKey:           "u",
			SecretKey:           "p",
			AuthMode:            AuthModePassword,
			InsecureSkipHostKey: true,
		}
		if err := cfg.Validate(); err == nil {
			t.Errorf("SFTP Validate accepted forbidden endpoint %q", ep)
		}
	}

	badDAV := []string{
		"http://169.254.169.254/dav",
		"http://[fd00:ec2::254]/dav",
		"https://metadata.google.internal/dav",
		"https://user:pass@cloud.example.com/dav",
		"https://cloud.example.com/dav/../etc",
		"https://cloud.example.com/dav?x=1",
	}
	for _, ep := range badDAV {
		cfg := Config{
			Platform:  PlatformWebDAV,
			Endpoint:  ep,
			Bucket:    "backups",
			AccessKey: "u",
			SecretKey: "p",
		}
		if err := cfg.Validate(); err == nil {
			t.Errorf("WebDAV Validate accepted forbidden endpoint %q", ep)
		}
	}
}
