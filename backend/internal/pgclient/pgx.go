package pgclient

import (
	"context"
	"fmt"
	"net"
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
}

// pgxConfig builds a pgx config from the shared ConnInfo so pgx and pg_dump
// see identical semantics (dev-plan P2 task 5). The password is injected
// programmatically AFTER parse (never into a printable connstring), and the
// allowed-key list keeps hostile parameters out even if the whitelist above
// ever regresses.
func pgxConfig(c *ConnInfo) (*pgx.ConnConfig, error) {
	dsn := fmt.Sprintf(
		"host=%s port=%s user=%s dbname=%s sslmode=%s",
		QuoteConninfo(c.Host),
		QuoteConninfo(c.Port),
		QuoteConninfo(c.User),
		QuoteConninfo(c.DBName),
		QuoteConninfo(c.SSLMode),
	)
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
	if pool := currentRootCAPool(); pool != nil && cfg.TLSConfig != nil {
		cfg.TLSConfig.RootCAs = pool
	}
	cfg.DialFunc = (&net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   netguard.DialControl,
	}).DialContext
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
// already-resolved IP list (preserving TLS SNI / verify-full hostname matching
// while eliminating DNS rebinding / TOCTOU between conflict checks and dial;
// Codex Review P1-2).
func ConnectPinned(ctx context.Context, c *ConnInfo, pinnedIPs []string) (*pgx.Conn, error) {
	cfg, err := pgxConfig(c)
	if err != nil {
		return nil, err
	}
	if len(pinnedIPs) > 0 {
		ips := append([]string(nil), pinnedIPs...)
		cfg.LookupFunc = func(_ context.Context, _ string) ([]string, error) {
			return ips, nil
		}
	}
	conn, err := pgxConnect(ctx, cfg)
	if err != nil {
		return nil, ClassifyError(err)
	}
	return conn, nil
}
