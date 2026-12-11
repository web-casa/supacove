package pgclient

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseURIMultiHostAndChannelBindingAndSessionAttrs(t *testing.T) {
	// 1) Neon official URI with channel_binding=require parses cleanly.
	neonURI := fmt.Sprintf("postgresql://%s:%s@ep-royal-sunset-pooler.c-5.us-west-2.aws.neon.tech/neondb?sslmode=require&channel_binding=require", "neondb_owner", "testpw")
	ci, err := ParseURI(neonURI)
	if err != nil {
		t.Fatalf("Neon URI with channel_binding=require failed: %v", err)
	}
	if ci.ChannelBinding != "require" || ci.SSLMode != "require" || len(ci.AllHosts()) != 1 {
		t.Fatalf("unexpected Neon ConnInfo: %+v", ci)
	}

	// 2) Multi-host HA URI (IPv4 + IPv6 + custom ports + target_session_attrs=prefer-standby).
	haURI := "postgresql://repuser:reppass@db-primary.example.com:5432,[2001:db8::2]:5433,db-standby.example.com/prod?sslmode=verify-full&channel_binding=prefer&target_session_attrs=prefer-standby&connect_timeout=10"
	ha, err := ParseURI(haURI)
	if err != nil {
		t.Fatalf("HA URI failed: %v", err)
	}
	if len(ha.Hosts) != 3 {
		t.Fatalf("expected 3 hosts, got %+v", ha.Hosts)
	}
	if ha.Hosts[0] != (HostPort{Host: "db-primary.example.com", Port: "5432"}) ||
		ha.Hosts[1] != (HostPort{Host: "2001:db8::2", Port: "5433"}) ||
		ha.Hosts[2] != (HostPort{Host: "db-standby.example.com", Port: "5432"}) {
		t.Fatalf("unexpected HA hosts: %+v", ha.Hosts)
	}
	if ha.TargetSessionAttrs != "prefer-standby" || ha.ChannelBinding != "prefer" || ha.IsLocal {
		t.Fatalf("unexpected HA attrs: %+v", ha)
	}

	// 3) DSNWithHostaddrs expands 1:1 per resolved IP across multiple hosts.
	dsn := ha.DSNWithHostaddrs([][]string{
		{"198.51.100.1", "198.51.100.2"},
		{"2001:db8::2"},
		{"198.51.100.9"},
	})
	for _, want := range []string{
		"host='db-primary.example.com,db-primary.example.com,2001:db8::2,db-standby.example.com'",
		"hostaddr='198.51.100.1,198.51.100.2,2001:db8::2,198.51.100.9'",
		"port='5432,5432,5433,5432'",
		"channel_binding='prefer'",
		"target_session_attrs='prefer-standby'",
	} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("DSNWithHostaddrs missing %s\ngot: %s", want, dsn)
		}
	}

	// 4) pgx v5.11 actually parses channel_binding, target_session_attrs & multi-host fallbacks!
	cfg, err := pgxConfig(ha)
	if err != nil {
		t.Fatalf("pgxConfig failed on HA + channel_binding + target_session_attrs: %v", err)
	}
	if cfg.Host != "db-primary.example.com" || cfg.Port != 5432 {
		t.Fatalf("unexpected primary pgx config: host=%s port=%d", cfg.Host, cfg.Port)
	}
	if len(cfg.Fallbacks) < 2 {
		t.Fatalf("expected multi-host pgx fallbacks >= 2, got %d", len(cfg.Fallbacks))
	}

	// 5) Reject invalid values & > MaxMultiHosts.
	for _, bad := range []string{
		"postgresql://u:p@h.example.com/db?sslmode=require&channel_binding=bogus",
		"postgresql://u:p@h.example.com/db?sslmode=require&target_session_attrs=master-only",
		"postgresql://u:p@h1.example.com,,h2.example.com/db?sslmode=require",
		"postgresql://u:p@h1,h2,h3,h4,h5,h6,h7,h8,h9/db?sslmode=require",
		"postgresql://u:p@localhost,remote.example.com/db", // mixed local+remote requires explicit sslmode!
	} {
		if _, err := ParseURI(bad); err == nil {
			t.Fatalf("expected error for invalid URI %q", bad)
		}
	}
}

func TestNeedsRootCA(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want bool
	}{
		{"verify-ca", true},
		{"verify-full", true},
		{" VERIFY-FULL ", true},
		{"require", false},
		{"prefer", false},
		{"allow", false},
		{"disable", false},
		{"", false},
	} {
		if got := NeedsRootCA(tc.mode); got != tc.want {
			t.Errorf("NeedsRootCA(%q) = %v, want %v", tc.mode, got, tc.want)
		}
	}
}
