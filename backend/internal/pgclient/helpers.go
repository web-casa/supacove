package pgclient

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/web-casa/supacove/backend/internal/netguard"
)

var (
	rootCAMu   sync.RWMutex
	rootCAPool *x509.CertPool
	rootCAPath string
)

// SetRootCAFile loads a custom PEM CA bundle (SB_PG_SSLROOTCERT) merged with
// system roots so managed/private-CA PostgreSQL servers can use verify-full or
// verify-ca (Pi Review P1-8). Passing an empty path resets to system roots.
func SetRootCAFile(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		rootCAMu.Lock()
		rootCAPool = nil
		rootCAPath = ""
		rootCAMu.Unlock()
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("SB_PG_SSLROOTCERT %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("SB_PG_SSLROOTCERT %s is not a regular file", path)
	}
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read SB_PG_SSLROOTCERT %s: %w", path, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return fmt.Errorf("SB_PG_SSLROOTCERT %s contains no valid PEM certificates", path)
	}
	rootCAMu.Lock()
	rootCAPool = pool
	rootCAPath = path
	rootCAMu.Unlock()
	return nil
}

// RootCAFile returns the configured SB_PG_SSLROOTCERT file path (or "").
func RootCAFile() string {
	rootCAMu.RLock()
	defer rootCAMu.RUnlock()
	return rootCAPath
}

// NeedsRootCA reports whether sslMode verifies server certificates against a
// root CA bundle ("verify-ca" or "verify-full"). libpq silently upgrades
// sslmode=require into verify-ca whenever PGSSLROOTCERT points to an existing
// file, which diverges from pgx and breaks managed providers using private CAs
// (e.g. Supabase poolers with sslmode=require) when SB_PG_SSLROOTCERT is set
// globally for another server.
func NeedsRootCA(sslMode string) bool {
	switch strings.ToLower(strings.TrimSpace(sslMode)) {
	case "verify-ca", "verify-full":
		return true
	default:
		return false
	}
}

func currentRootCAPool() *x509.CertPool {
	rootCAMu.RLock()
	defer rootCAMu.RUnlock()
	return rootCAPool
}

// ResolvePinned validates host against netguard and resolves all allowed IP
// addresses (normalizing IPv4-mapped IPv6 addresses) for libpq hostaddr pinning
// and anti-self-target comparisons (Pi Review P1-5).
func ResolvePinned(ctx context.Context, host string, resolveFn func(context.Context, string) ([]net.IP, error)) ([]string, error) {
	if err := netguard.CheckHost(host); err != nil {
		return nil, err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := netguard.CheckAddr(addr); err != nil {
			return nil, err
		}
		return []string{addr.Unmap().String()}, nil
	}
	var ips []net.IP
	if resolveFn != nil {
		var err error
		ips, err = resolveFn(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve host %q: %w", host, err)
		}
	} else {
		rCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupIPAddr(rCtx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve host %q: %w", host, err)
		}
		ips = make([]net.IP, 0, len(addrs))
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	allowed := make([]string, 0, len(ips))
	seen := make(map[string]struct{}, len(ips))
	var lastErr error
	for _, ip := range ips {
		if err := netguard.Check(ip); err != nil {
			lastErr = err
			continue
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			s := addr.Unmap().String()
			if _, dup := seen[s]; !dup {
				seen[s] = struct{}{}
				allowed = append(allowed, s)
			}
		}
	}
	if len(allowed) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("host %q resolved to no allowed IP addresses", host)
	}
	return allowed, nil
}

// TimescaleInternalSchemas lists TimescaleDB's internal catalog/chunk schemas.
// Filtered symmetrically across source inspection, archive TOC indexing,
// restored catalog auditing, and row counting (Pi Review P0-3) so hypertable
// chunks never cause TOC mismatches or double-counted rows.
var TimescaleInternalSchemas = []string{
	"_timescaledb_internal",
	"_timescaledb_catalog",
	"_timescaledb_config",
	"_timescaledb_cache",
	"timescaledb_information",
	"timescaledb_experimental",
}

// IsTimescaleInternalSchema reports whether schema is a TimescaleDB internal
// catalog or chunk schema.
func IsTimescaleInternalSchema(schema string) bool {
	switch schema {
	case "_timescaledb_internal",
		"_timescaledb_catalog",
		"_timescaledb_config",
		"_timescaledb_cache",
		"timescaledb_information",
		"timescaledb_experimental":
		return true
	}
	return false
}

// ExcludedInternalSchemasSQL is the shared SQL IN-list of system + TimescaleDB
// internal schemas used consistently across source and restored catalog queries.
const ExcludedInternalSchemasSQL = `'pg_catalog','information_schema','pg_toast','_timescaledb_internal','_timescaledb_catalog','_timescaledb_config','_timescaledb_cache','timescaledb_information','timescaledb_experimental'`
