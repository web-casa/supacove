// Package pgclient tests and inspects target PostgreSQL servers, and shares
// its connection semantics with the pg_dump executor so both see the same
// host/user/db/TLS view (dev-plan P2 task 5).
package pgclient

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/web-casa/supacove/backend/internal/netguard"
)

// ErrClass classifies failures into the seven job error classes plus unknown
// (dev-plan P2 task 4).
type ErrClass string

const (
	ClassNetwork    ErrClass = "network"
	ClassAuth       ErrClass = "auth"
	ClassPermission ErrClass = "permission"
	ClassClientVer  ErrClass = "client_version"
	ClassDisk       ErrClass = "disk"
	ClassStorageUp  ErrClass = "storage_upload"
	ClassVerify     ErrClass = "verification"
	ClassUnknown    ErrClass = "unknown"
)

// Allowed URI query parameters. Everything else — notably passfile,
// service, sslkey, sslcert, options — is rejected: credentials and
// connection behaviour must flow through this application only (dev-plan
// P2 task 2). pgx additionally enforces ConnStringAllowedKeys as a second
// line of defense.

var sslmodes = map[string]bool{
	"disable": true, "allow": true, "prefer": true, "require": true,
	"verify-ca": true, "verify-full": true,
}

var channelBindings = map[string]bool{
	"prefer": true, "require": true, "disable": true,
}

var targetSessionAttrsAllowed = map[string]bool{
	"any": true, "read-write": true, "read-only": true,
	"primary": true, "standby": true, "prefer-standby": true,
}

// MaxMultiHosts bounds comma-separated HA host lists in a single PostgreSQL URI
// to prevent DNS/connect fan-out abuse.
const MaxMultiHosts = 8

// HostPort represents one endpoint in a single-host or multi-host PostgreSQL URI.
type HostPort struct {
	Host string `json:"host"`
	Port string `json:"port"`
}

// ConnInfo is the parsed, validated view of a target database. It contains
// everything pgx and pg_dump need and nothing else.
type ConnInfo struct {
	Host               string     // primary (first) host for backwards compatibility
	Port               string     // primary (first) port for backwards compatibility
	Hosts              []HostPort // full ordered list of HA endpoints (len >= 1 when parsed)
	User               string
	Password           string
	DBName             string
	SSLMode            string // validated libpq sslmode
	Timeout            string // connect_timeout seconds, empty = driver default
	AppName            string
	ChannelBinding     string // "", prefer, require, disable
	TargetSessionAttrs string // "", any, read-write, read-only, primary, standby, prefer-standby
	// ExplicitTLS records whether the user chose sslmode themselves.
	// Registration of NON-LOCAL targets without an explicit sslmode is
	// rejected (round-1 review P1-09: no silent plaintext/prefer fallback).
	ExplicitTLS bool
	IsLocal     bool
}

// AllHosts returns the ordered endpoint list, falling back to {Host, Port}
// when a ConnInfo struct was constructed directly without setting Hosts.
func (c *ConnInfo) AllHosts() []HostPort {
	if len(c.Hosts) > 0 {
		return c.Hosts
	}
	p := strings.TrimSpace(c.Port)
	if p == "" {
		p = "5432"
	}
	return []HostPort{{Host: c.Host, Port: p}}
}

var hostLabelRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.\-]*[A-Za-z0-9])?$`)

// classifyHost accepts IPv4, IPv6 (from url.Hostname(), brackets already
// removed) and plain DNS names; rejects everything else. Round-1 review
// P2-09: legal IPv6 literals must not be refused.
func classifyHost(host string) error {
	if host == "" {
		return errors.New("empty host")
	}
	if strings.Contains(host, "%") || strings.Contains(host, ",") {
		return errors.New("zone identifiers and multi-host lists are not supported")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return errors.New("IPv6 zone identifiers are not supported")
		}
		if err := netguard.CheckAddr(ip); err != nil {
			return err
		}
		return nil
	}
	if err := netguard.CheckHost(host); err != nil {
		return err
	}
	if !hostLabelRe.MatchString(host) {
		return fmt.Errorf("invalid host %q", host)
	}
	return nil
}

// parseHostList splits a libpq comma-separated host[:port] authority list
// (supporting IPv4, DNS names, and bracketed [IPv6]:port literals) into
// validated HostPort entries.
func parseHostList(rawHostPort string) ([]HostPort, error) {
	if rawHostPort == "" {
		return nil, errors.New("URI is missing the host")
	}
	parts := strings.Split(rawHostPort, ",")
	if len(parts) > MaxMultiHosts {
		return nil, fmt.Errorf("too many hosts in connection URI (max %d)", MaxMultiHosts)
	}
	out := make([]HostPort, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			return nil, errors.New("empty host entry in multi-host URI")
		}
		var host, port string
		if strings.HasPrefix(seg, "[") {
			end := strings.IndexByte(seg, ']')
			if end < 0 {
				return nil, errors.New("unclosed IPv6 literal in connection URI")
			}
			host = seg[1:end]
			rest := seg[end+1:]
			if rest != "" {
				if !strings.HasPrefix(rest, ":") {
					return nil, fmt.Errorf("invalid port separator in host %q", seg)
				}
				port = rest[1:]
			}
		} else {
			if idx := strings.LastIndexByte(seg, ':'); idx >= 0 {
				if strings.IndexByte(seg[:idx], ':') >= 0 {
					return nil, errors.New("IPv6 literals must be enclosed in brackets [...]")
				}
				host = seg[:idx]
				port = seg[idx+1:]
			} else {
				host = seg
			}
		}
		if err := classifyHost(host); err != nil {
			return nil, err
		}
		if port == "" {
			port = "5432"
		} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("invalid port %q", port)
		}
		if err := rejectConninfoControlBytes(host, port); err != nil {
			return nil, err
		}
		out = append(out, HostPort{Host: host, Port: port})
	}
	return out, nil
}

// ParseURI validates and decomposes a postgres:// connection URI (single-host
// or libpq multi-host comma-separated HA URI). The password never leaves this
// struct except to PGPASSFILE / pgx. Query parse errors are propagated, never
// silently downgraded (round-1 review P1-09).
func ParseURI(raw string) (*ConnInfo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("connection URI is empty")
	}
	var scheme, afterScheme string
	switch {
	case strings.HasPrefix(trimmed, "postgresql://"):
		scheme = "postgresql"
		afterScheme = trimmed[len("postgresql://"):]
	case strings.HasPrefix(trimmed, "postgres://"):
		scheme = "postgres"
		afterScheme = trimmed[len("postgres://"):]
	default:
		if strings.Contains(trimmed, "://") {
			return nil, errors.New("URI scheme must be postgres:// or postgresql://")
		}
		return nil, errors.New("connection URI is not a valid URL")
	}
	if strings.Contains(afterScheme, "#") {
		return nil, errors.New("connection URI must not contain a fragment")
	}
	var rawQuery string
	if qIdx := strings.IndexByte(afterScheme, '?'); qIdx >= 0 {
		rawQuery = afterScheme[qIdx+1:]
		afterScheme = afterScheme[:qIdx]
	}
	var rawAuthority, rawPath string
	if slashIdx := strings.IndexByte(afterScheme, '/'); slashIdx >= 0 {
		rawAuthority = afterScheme[:slashIdx]
		rawPath = afterScheme[slashIdx:]
	} else {
		rawAuthority = afterScheme
	}
	atIdx := strings.LastIndexByte(rawAuthority, '@')
	if atIdx < 0 {
		return nil, errors.New("URI is missing the user")
	}
	rawUserInfo := rawAuthority[:atIdx]
	rawHostPort := rawAuthority[atIdx+1:]

	hosts, err := parseHostList(rawHostPort)
	if err != nil {
		return nil, err
	}
	// Parse userinfo + path + query via net/url using a safe placeholder host so
	// standard percent-decoding matches Go's url.Parse byte-for-byte without
	// failing on multi-host commas.
	synthetic := scheme + "://" + rawUserInfo + "@placeholder" + rawPath
	if rawQuery != "" {
		synthetic += "?" + rawQuery
	}
	u, err := url.Parse(synthetic)
	if err != nil {
		// Never echo the input back: url.Error embeds the full URI with
		// credentials (round-1 review P1-02).
		return nil, errors.New("connection URI is not a valid URL")
	}
	if rawQuery != "" {
		if _, qerr := url.ParseQuery(rawQuery); qerr != nil {
			return nil, errors.New("connection URI query string is malformed")
		}
	}
	if u.User == nil || u.User.Username() == "" {
		return nil, errors.New("URI is missing the user")
	}
	pw, _ := u.User.Password()
	if u.Path == "" || u.Path == "/" {
		return nil, errors.New("URI is missing the database name")
	}
	dbname := strings.TrimPrefix(u.Path, "/")
	if err := rejectConninfoControlBytes(u.User.Username(), pw, dbname); err != nil {
		return nil, err
	}

	q := u.Query()
	ci := &ConnInfo{
		Host:     hosts[0].Host,
		Port:     hosts[0].Port,
		Hosts:    hosts,
		User:     u.User.Username(),
		Password: pw,
		DBName:   dbname,
	}
	explicitTLS := false
	for key, vals := range q {
		if len(vals) != 1 {
			return nil, fmt.Errorf("parameter %q must appear exactly once", key)
		}
		v := vals[0]
		switch key {
		case "sslmode":
			if !sslmodes[v] {
				return nil, fmt.Errorf("invalid sslmode %q", v)
			}
			ci.SSLMode = v
			explicitTLS = true
		case "connect_timeout":
			if n, err := strconv.Atoi(v); err != nil || n < 0 || n > 600 {
				return nil, fmt.Errorf("invalid connect_timeout %q", v)
			}
			ci.Timeout = v
		case "application_name":
			if len(v) > 100 {
				return nil, errors.New("application_name too long")
			}
			if err := rejectConninfoControlBytes(v); err != nil {
				return nil, fmt.Errorf("application_name: %w", err)
			}
			ci.AppName = v
		case "channel_binding":
			if !channelBindings[v] {
				return nil, fmt.Errorf("invalid channel_binding %q (allowed: prefer, require, disable)", v)
			}
			ci.ChannelBinding = v
		case "target_session_attrs":
			if !targetSessionAttrsAllowed[v] {
				return nil, fmt.Errorf("invalid target_session_attrs %q", v)
			}
			ci.TargetSessionAttrs = v
		default:
			return nil, fmt.Errorf("unsupported connection parameter %q (only sslmode, connect_timeout, application_name, channel_binding, target_session_attrs are allowed)", key)
		}
	}
	allLocal := true
	for _, hp := range hosts {
		if hp.Host != "localhost" && !isLoopbackIP(hp.Host) {
			allLocal = false
			break
		}
	}
	ci.IsLocal = allLocal
	if ci.SSLMode == "" {
		// Round-1 review P1-09: remote targets must choose TLS semantics
		// explicitly; localhost keeps the comfortable prefer default.
		if ci.IsLocal {
			ci.SSLMode = "prefer"
		} else {
			return nil, errors.New(
				"remote connections must set sslmode explicitly (recommend verify-full; allow/prefer/require/verify-ca/disable are accepted for explicit choices)")
		}
	}
	ci.ExplicitTLS = explicitTLS
	return ci, nil
}

func isLoopbackIP(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// rejectConninfoControlBytes refuses characters that could break libpq
// keyword/value parsing or the PGPASSFILE line format, even after escaping:
// NUL and every byte libpq treats as whitespace (round-1 review P1-03).
func rejectConninfoControlBytes(fields ...string) error {
	for _, f := range fields {
		if strings.ContainsAny(f, "\x00\r\n\v\f") {
			return errors.New("connection fields must not contain control characters (NUL, CR, LF, VT, FF)")
		}
	}
	return nil
}

// QuoteConninfo renders one keyword/value element per libpq conninfo rules:
// every value is single-quoted; backslash and single quote are escaped. All
// values are quoted — including empty strings, whose unquoted form would be
// swallowed as a missing token (round-1 review P2-02).
func QuoteConninfo(v string) string {
	q := strings.ReplaceAll(v, "\\", "\\\\")
	q = strings.ReplaceAll(q, "'", "\\'")
	return "'" + q + "'"
}

// DSN returns the libpq keyword/value conninfo WITHOUT any password — the
// password travels exclusively via PGPASSFILE (protocol A).
func (c *ConnInfo) DSN() string {
	eps := c.AllHosts()
	hosts := make([]string, len(eps))
	ports := make([]string, len(eps))
	for i, ep := range eps {
		hosts[i] = ep.Host
		ports[i] = ep.Port
	}
	return c.formatDSN(strings.Join(hosts, ","), strings.Join(ports, ","), "")
}

// DSNWithHostaddr returns the libpq conninfo with an explicit hostaddr list
// for a single-host ConnInfo (backwards-compatible wrapper around DSNWithHostaddrs).
func (c *ConnInfo) DSNWithHostaddr(ips []string) string {
	if len(ips) == 0 {
		return c.DSN()
	}
	return c.DSNWithHostaddrs([][]string{ips})
}

// DSNWithHostaddrs expands multi-host endpoints 1:1 against each host's
// netguard-validated resolved IP addresses so libpq's comma-separated host,
// port, and hostaddr lists have identical cardinality (preserving TLS SNI,
// verify-full hostname checks, and .pgpass matching across HA failover).
func (c *ConnInfo) DSNWithHostaddrs(perHostIPs [][]string) string {
	eps := c.AllHosts()
	if len(perHostIPs) == 0 || len(perHostIPs) != len(eps) {
		return c.DSN()
	}
	var hosts, ports, addrs []string
	for i := 0; i < len(eps) && i < len(perHostIPs); i++ {
		ep := eps[i]
		ips := perHostIPs[i]
		if len(ips) == 0 {
			return c.DSN()
		}
		for _, ip := range ips {
			hosts = append(hosts, ep.Host)
			ports = append(ports, ep.Port)
			addrs = append(addrs, ip)
		}
	}
	return c.formatDSN(strings.Join(hosts, ","), strings.Join(ports, ","), strings.Join(addrs, ","))
}

func (c *ConnInfo) formatDSN(hostCSV, portCSV, hostaddrCSV string) string {
	parts := []string{
		"host=" + QuoteConninfo(hostCSV),
	}
	if hostaddrCSV != "" {
		parts = append(parts, "hostaddr="+QuoteConninfo(hostaddrCSV))
	}
	parts = append(parts,
		"port="+QuoteConninfo(portCSV),
		"user="+QuoteConninfo(c.User),
		"dbname="+QuoteConninfo(c.DBName),
		"sslmode="+QuoteConninfo(c.SSLMode),
	)
	if c.ChannelBinding != "" {
		parts = append(parts, "channel_binding="+QuoteConninfo(c.ChannelBinding))
	}
	if c.TargetSessionAttrs != "" {
		parts = append(parts, "target_session_attrs="+QuoteConninfo(c.TargetSessionAttrs))
	}
	if c.Timeout != "" {
		parts = append(parts, "connect_timeout="+QuoteConninfo(c.Timeout))
	}
	if c.AppName != "" {
		parts = append(parts, "application_name="+QuoteConninfo(c.AppName))
	}
	return strings.Join(parts, " ")
}

// KeywordView is the credential-free summary safe for logs and APIs.
func (c *ConnInfo) KeywordView() string {
	eps := c.AllHosts()
	hp := make([]string, len(eps))
	for i, ep := range eps {
		hp[i] = ep.Host + ":" + ep.Port
	}
	extra := ""
	if c.ChannelBinding != "" {
		extra += ", channel_binding " + c.ChannelBinding
	}
	if c.TargetSessionAttrs != "" {
		extra += ", target_session_attrs " + c.TargetSessionAttrs
	}
	return fmt.Sprintf("%s/%s (user %s, sslmode %s%s)", strings.Join(hp, ","), c.DBName, c.User, c.SSLMode, extra)
}

var pgVersionRe = regexp.MustCompile(`PostgreSQL (\d+)(?:\.|beta|rc|$|\s)`)

// ServerMajor extracts the major version from a server version string such
// as "PostgreSQL 18.4 (Debian ...)".
func ServerMajor(version string) (int, error) {
	m := pgVersionRe.FindStringSubmatch(version)
	if m == nil {
		return 0, fmt.Errorf("unrecognized server version string")
	}
	return strconv.Atoi(m[1])
}
