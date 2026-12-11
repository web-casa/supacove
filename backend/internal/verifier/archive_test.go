package verifier

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/web-casa/supacove/backend/internal/agekey"
)

func buildEncryptedTar(t *testing.T, recipient string, entries []struct {
	hdr  tar.Header
	body []byte
}) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg && h.Size == 0 {
			h.Size = int64(len(e.body))
		}
		if h.Mode == 0 {
			h.Mode = 0o600
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("write header %s: %v", h.Name, err)
		}
		if h.Typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("write body %s: %v", h.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	outPath := filepath.Join(t.TempDir(), "backup.dir.tar.age")
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := agekey.EncryptStream(recipient, &buf, f); err != nil {
		_ = f.Close()
		t.Fatalf("encrypt tar: %v", err)
	}
	_ = f.Close()
	return outPath
}

func TestExtractDirectoryTarArchiveValidPG18Files(t *testing.T) {
	id, rec, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ct := buildEncryptedTar(t, rec, []struct {
		hdr  tar.Header
		body []byte
	}{
		{tar.Header{Name: "toc.dat", Mode: 0o777}, []byte("PGDMP-TOC")},
		{tar.Header{Name: "3142.dat.gz"}, []byte("gz-table")},
		{tar.Header{Name: "3143.dat.zst"}, []byte("zst-table")},
		{tar.Header{Name: "3144.dat.lz4"}, []byte("lz4-table")},
		{tar.Header{Name: "3145.dat"}, []byte("raw-table")},
		{tar.Header{Name: "blob_16385.dat.gz"}, []byte("lo-data")},
		{tar.Header{Name: "blobs_3146.toc"}, []byte("16385 blob_16385.dat.gz\n")},
		{tar.Header{Name: "blobs.toc"}, []byte("16385 blob_16385.dat\n")},
	})

	dest := filepath.Join(t.TempDir(), "dumpdir")
	if err := extractDirectoryTarArchive(context.Background(), id, ct, dest, 1<<20); err != nil {
		t.Fatalf("extract valid PG 18 directory tar failed: %v", err)
	}
	st, err := os.Stat(filepath.Join(dest, "toc.dat"))
	if err != nil {
		t.Fatalf("stat toc.dat: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("expected forced mode 0600 (stripping header 0777), got %o", st.Mode().Perm())
	}
}

func TestExtractDirectoryTarArchiveRejectsHostileArchives(t *testing.T) {
	id, rec, err := agekey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		cap     int64
		entries []struct {
			hdr  tar.Header
			body []byte
		}
	}{
		{
			name: "path traversal",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "toc.dat"}, []byte("toc")},
				{tar.Header{Name: "../evil.dat"}, []byte("x")},
			},
		},
		{
			name: "subdirectory path",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "sub/toc.dat"}, []byte("toc")},
			},
		},
		{
			name: "symlink entry",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "toc.dat"}, []byte("toc")},
				{tar.Header{Name: "1.dat", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, nil},
			},
		},
		{
			name: "duplicate filename",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "toc.dat"}, []byte("toc1")},
				{tar.Header{Name: "toc.dat"}, []byte("toc2")},
			},
		},
		{
			name: "disallowed filename",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "toc.dat"}, []byte("toc")},
				{tar.Header{Name: "evil.sql"}, []byte("DROP TABLE x;")},
			},
		},
		{
			name: "missing toc.dat",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "123.dat.gz"}, []byte("data")},
			},
		},
		{
			name: "empty toc.dat",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "toc.dat"}, []byte{}},
			},
		},
		{
			name: "byte cap exceeded",
			cap:  32,
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{tar.Header{Name: "toc.dat"}, bytes.Repeat([]byte("A"), 64)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ct := buildEncryptedTar(t, rec, tc.entries)
			capBytes := tc.cap
			if capBytes == 0 {
				capBytes = 1 << 20
			}
			dest := filepath.Join(t.TempDir(), "dumpdir")
			if err := extractDirectoryTarArchive(context.Background(), id, ct, dest, capBytes); err == nil {
				t.Errorf("expected hostile archive %q to be rejected", tc.name)
			}
		})
	}
}
