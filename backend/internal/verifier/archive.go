package verifier

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/web-casa/supacove/backend/internal/agekey"
)

const (
	// maxArchiveFiles caps total files unpacked from a pg_dump -Fd tar archive.
	maxArchiveFiles = 100_000
	// minArchiveExtractCapBytes ensures small compressed dumps have ample room
	// when extracted while still bounding tar-bomb attacks.
	minArchiveExtractCapBytes int64 = 1 << 30 // 1 GiB
)

// Strict pg_dump -Fd directory file allowlist empirically verified against
// PostgreSQL 18 (gzip, zstd, lz4, Large Objects, and --statistics):
//   - toc.dat (always uncompressed; --statistics is embedded inside toc.dat)
//   - <dumpId>.dat(.gz|.lz4|.zst)?
//   - blob_<oid>.dat(.gz|.lz4|.zst)?
//   - blobs_<dumpId>.toc (PG 16+) and blobs.toc (PG 14-15)
var (
	fdTocDatRe   = regexp.MustCompile(`^toc\.dat$`)
	fdTableDatRe = regexp.MustCompile(`^[0-9]+\.dat(\.(gz|lz4|zst))?$`)
	fdBlobDatRe  = regexp.MustCompile(`^blob_[0-9]+\.dat(\.(gz|lz4|zst))?$`)
	fdBlobsTocRe = regexp.MustCompile(`^blobs(_[0-9]+)?\.toc$`)
)

// isAllowedPGDumpDirEntry enforces the zero-trust basename allowlist for
// pg_dump -Fd directory archives.
func isAllowedPGDumpDirEntry(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\\\x00") || filepath.Base(name) != name {
		return false
	}
	return fdTocDatRe.MatchString(name) ||
		fdTableDatRe.MatchString(name) ||
		fdBlobDatRe.MatchString(name) ||
		fdBlobsTocRe.MatchString(name)
}

// extractDirectoryTarArchive streams age decryption directly into a tar reader
// (zero intermediate .tar file on disk) and unpacks validated pg_dump -Fd files
// into destDir with forced 0600 permissions, duplicate rejection, file count
// cap, byte cap, and a post-extract toc.dat non-empty assertion (Pi P0-1).
func extractDirectoryTarArchive(ctx context.Context, identity, ciphertextPath, destDir string, maxExtractBytes int64) error {
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return fmt.Errorf("create dumpdir: %w", err)
	}
	if maxExtractBytes <= 0 {
		maxExtractBytes = minArchiveExtractCapBytes
		if st, err := os.Stat(ciphertextPath); err == nil && st.Size() > 0 {
			if scaled := st.Size() * 16; scaled > maxExtractBytes {
				maxExtractBytes = scaled
			}
		}
	}

	in, err := os.Open(ciphertextPath)
	if err != nil {
		return err
	}
	defer in.Close()

	pr, pw := io.Pipe()
	var decErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		decErr = agekey.DecryptStream(identity, in, pw)
		_ = pw.CloseWithError(decErr)
	}()

	extractErr := unpackPGDumpTar(ctx, pr, destDir, maxExtractBytes)
	_ = pr.Close()
	<-done

	if extractErr != nil {
		return extractErr
	}
	if decErr != nil {
		return decErr
	}
	return nil
}

func unpackPGDumpTar(ctx context.Context, r io.Reader, destDir string, maxExtractBytes int64) error {
	tr := tar.NewReader(r)
	seen := make(map[string]struct{})
	var fileCount int
	var totalBytes int64

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read directory tar header: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("directory archive entry %q has forbidden tar type %q (only regular files allowed)", hdr.Name, string(hdr.Typeflag))
		}
		if !isAllowedPGDumpDirEntry(hdr.Name) {
			return fmt.Errorf("directory archive entry %q rejected by pg_dump -Fd allowlist", hdr.Name)
		}
		if _, dup := seen[hdr.Name]; dup {
			return fmt.Errorf("directory archive contains duplicate entry %q", hdr.Name)
		}
		seen[hdr.Name] = struct{}{}

		fileCount++
		if fileCount > maxArchiveFiles {
			return fmt.Errorf("directory archive exceeds maximum file limit (%d)", maxArchiveFiles)
		}
		if hdr.Size < 0 {
			return fmt.Errorf("directory archive entry %q has negative size", hdr.Name)
		}
		if totalBytes+hdr.Size > maxExtractBytes {
			return fmt.Errorf("directory archive exceeds maximum extracted size limit (%d bytes)", maxExtractBytes)
		}

		cleanDest := filepath.Clean(destDir)
		dstPath := filepath.Join(cleanDest, hdr.Name) //nolint:gosec // G305: hdr.Name is strictly validated by isAllowedPGDumpDirEntry (basename-only allowlist) and containment check below
		if !strings.HasPrefix(dstPath, cleanDest+string(os.PathSeparator)) {
			return fmt.Errorf("directory archive entry %q escapes destination directory", hdr.Name)
		}
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("create extracted file %q: %w", hdr.Name, err)
		}
		remaining := maxExtractBytes - totalBytes
		n, copyErr := io.Copy(out, io.LimitReader(tr, remaining+1))
		closeErr := out.Close()
		if copyErr != nil {
			return fmt.Errorf("extract %q: %w", hdr.Name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close %q: %w", hdr.Name, closeErr)
		}
		if n > remaining {
			return fmt.Errorf("directory archive exceeded extracted size cap (%d bytes) while reading %q", maxExtractBytes, hdr.Name)
		}
		totalBytes += n
	}

	tocPath := filepath.Join(destDir, "toc.dat")
	st, err := os.Stat(tocPath)
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return errors.New("directory archive is missing a non-empty toc.dat")
	}
	return nil
}
