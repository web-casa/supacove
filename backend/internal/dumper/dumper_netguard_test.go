package dumper

import (
	"context"
	"net"
	"os/exec"
	"strings"
	"testing"

	"github.com/web-casa/supacove/backend/internal/pgclient"
)

func TestGuardedDSNFiltersForbiddenIPsAndPreservesHost(t *testing.T) {
	conn := &pgclient.ConnInfo{
		Host:    "db.example.com",
		Port:    "5432",
		User:    "app",
		DBName:  "appdb",
		SSLMode: "verify-full",
	}
	cfg := &Config{
		ResolveHost: func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{
				net.ParseIP("169.254.169.254"),
				net.ParseIP("93.184.216.34"),
				net.ParseIP("93.184.216.34"), // duplicate should be deduplicated
				net.ParseIP("fe80::1"),
				net.ParseIP("2606:2800:220:1:248:1893:25c8:1946"),
			}, nil
		},
	}
	dsn, err := cfg.guardedDSN(t.Context(), conn)
	if err != nil {
		t.Fatalf("guardedDSN failed: %v", err)
	}
	// libpq requires host count == hostaddr count.
	if !strings.Contains(dsn, "host='db.example.com,db.example.com'") {
		t.Fatalf("expected repeated original host matching hostaddr count, got: %s", dsn)
	}
	if !strings.Contains(dsn, "hostaddr='93.184.216.34,2606:2800:220:1:248:1893:25c8:1946'") {
		t.Fatalf("expected filtered allowed IPs in hostaddr, got: %s", dsn)
	}
	if strings.Contains(dsn, "169.254.169.254") || strings.Contains(dsn, "fe80::1") {
		t.Fatalf("forbidden IP survived into DSN: %s", dsn)
	}
}

func TestGuardedDSNFailsClosedWhenAllIPsForbidden(t *testing.T) {
	conn := &pgclient.ConnInfo{
		Host:    "rebind.example.com",
		Port:    "5432",
		User:    "app",
		DBName:  "appdb",
		SSLMode: "require",
	}
	cfg := &Config{
		ResolveHost: func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("169.254.169.254"), net.ParseIP("fd00:ec2::254")}, nil
		},
	}
	if _, err := cfg.guardedDSN(t.Context(), conn); err == nil {
		t.Fatal("expected guardedDSN to fail closed when all resolved IPs are forbidden")
	}
}

// TestGuardedDSNMultiHostaddrAcceptedByLibpq invokes a real pg_dump binary (if
// present on the host) against a multi-IP guardedDSN and asserts libpq parses
// the conninfo cleanly (no "could not match 1 host names to 2 hostaddr values").
func TestGuardedDSNMultiHostaddrAcceptedByLibpq(t *testing.T) {
	pgDump, _, _, err := (&Config{}).FindClient(14)
	if err != nil {
		t.Skipf("no local pg_dump binary available: %v", err)
	}
	// Pick an unused loopback port so connection fails fast with ECONNREFUSED.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()

	conn := &pgclient.ConnInfo{
		Host:    "multi.example.com",
		Port:    port,
		User:    "app",
		DBName:  "appdb",
		SSLMode: "disable",
		Timeout: "1",
	}
	cfg := &Config{
		ResolveHost: func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.2")}, nil
		},
	}
	dsn, err := cfg.guardedDSN(t.Context(), conn)
	if err != nil {
		t.Fatalf("guardedDSN failed: %v", err)
	}
	out, _ := exec.CommandContext(t.Context(), pgDump, "--dbname="+dsn).CombinedOutput()
	msg := string(out)
	if strings.Contains(msg, "could not match") {
		t.Fatalf("libpq rejected multi-hostaddr DSN: %s\noutput:\n%s", dsn, msg)
	}
	if !strings.Contains(msg, "127.0.0.1") || !strings.Contains(msg, "127.0.0.2") {
		t.Fatalf("expected libpq to attempt both pinned hostaddrs, got:\n%s", msg)
	}
}
