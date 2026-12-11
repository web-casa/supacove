package pgclient

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/web-casa/supacove/backend/internal/netguard"
)

// pgxAllowedKeys is the second defense line behind URI whitelisting: pgx
// itself refuses any connstring key outside this set (round-1 review P1-03).
var pgxAllowedKeys = []string{
	"host", "port", "user", "password", "dbname", "sslmode",
	"connect_timeout", "application_name",
	"channel_binding", "target_session_attrs",
}

// pgxConfig builds a pgx config from the shared ConnInfo so pgx and pg_dump
// see identical semantics (dev-plan P2 task 5). The password is injected
// programmatically AFTER parse (never into a printable connstring), and the
// allowed-key list keeps hostile parameters out even if the whitelist above
// ever regresses.
func pgxConfig(c *ConnInfo) (*pgx.ConnConfig, error) {
	eps := c.AllHosts()
	hosts := make([]string, len(eps))
	ports := make([]string, len(eps))
	for i, ep := range eps {
		hosts[i] = ep.Host
		ports[i] = ep.Port
	}
	dsn := fmt.Sprintf(
		"host=%s port=%s user=%s dbname=%s sslmode=%s",
		QuoteConninfo(strings.Join(hosts, ",")),
		QuoteConninfo(strings.Join(ports, ",")),
		QuoteConninfo(c.User),
		QuoteConninfo(c.DBName),
		QuoteConninfo(c.SSLMode),
	)
	if c.ChannelBinding != "" {
		dsn += " channel_binding=" + QuoteConninfo(c.ChannelBinding)
	}
	if c.TargetSessionAttrs != "" {
		dsn += " target_session_attrs=" + QuoteConninfo(c.TargetSessionAttrs)
	}
	if c.Timeout != "" {
		dsn += " connect_timeout=" + QuoteConninfo(c.Timeout)
	}
	opts := pgx.ParseConfigOptions{
		ParseConfigOptions: pgconn.ParseConfigOptions{
			ConnStringAllowedKeys: pgxAllowedKeys,
		},
	}
	cfg, err := pgx.ParseConfigWithOptions(dsn, opts)
	if err != nil {
		return nil, err
	}
	cfg.Password = c.Password
	pool := currentRootCAPool()
	if pool != nil && cfg.TLSConfig != nil {
		cfg.TLSConfig.RootCAs = pool
	}
	dialFn := (&net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   netguard.DialControl,
	}).DialContext
	cfg.DialFunc = dialFn
	for _, fb := range cfg.Fallbacks {
		if pool != nil && fb.TLSConfig != nil {
			fb.TLSConfig.RootCAs = pool
		}
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	appName := c.AppName
	if appName == "" {
		appName = "supacove"
	}
	cfg.RuntimeParams["application_name"] = appName
	return cfg, nil
}

func pgxConnect(ctx context.Context, cfg *pgx.ConnConfig) (*pgx.Conn, error) {
	return pgx.ConnectConfig(ctx, cfg)
}

// Connect opens a netguard-protected pgx connection using ConnInfo and any
// configured SB_PG_SSLROOTCERT CA bundle. Callers must Close the connection.
func Connect(ctx context.Context, c *ConnInfo) (*pgx.Conn, error) {
	return ConnectPinned(ctx, c, nil)
}

// ConnectPinned opens a netguard-protected pgx connection pinned to an
// already-resolved IP list for a single-host ConnInfo.
func ConnectPinned(ctx context.Context, c *ConnInfo, pinnedIPs []string) (*pgx.Conn, error) {
	if len(pinnedIPs) == 0 {
		return ConnectPinnedByHost(ctx, c, nil)
	}
	byHost := map[string][]string{
		strings.ToLower(strings.TrimSpace(c.Host)): pinnedIPs,
	}
	return ConnectPinnedByHost(ctx, c, byHost)
}

// ConnectPinnedByHost opens a netguard-protected pgx connection pinned per
// hostname (supporting single-host and multi-host HA failover without DNS
// rebinding or collapsing fallback hosts onto host 1; Pi Review P1-2).
func ConnectPinnedByHost(ctx context.Context, c *ConnInfo, pinnedByHost map[string][]string) (*pgx.Conn, error) {
	cfg, err := pgxConfig(c)
	if err != nil {
		return nil, err
	}
	if len(pinnedByHost) > 0 {
		lookupMap := make(map[string][]string, len(pinnedByHost))
		for h, ips := range pinnedByHost {
			lookupMap[strings.ToLower(strings.TrimSpace(h))] = append([]string(nil), ips...)
		}
		cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) {
			ips, ok := lookupMap[strings.ToLower(strings.TrimSpace(host))]
			if !ok || len(ips) == 0 {
				return nil, fmt.Errorf("host %q has no pinned netguard-approved addresses", host)
			}
			return ips, nil
		}
	}
	conn, err := pgxConnect(ctx, cfg)
	if err != nil {
		return nil, ClassifyError(err)
	}
	return conn, nil
}
