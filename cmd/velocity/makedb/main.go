//go:build ignore

// Command makedb makes the Postgres database DB_URL names when the server
// says it is missing and runs on this machine. velocity new runs it in the
// app's folder with go run, so it reads the app's settings and connects with
// the app's own Postgres driver.
//
// It prints one line, never an error that may quote DB_URL. It makes
// databases and does nothing else to one.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"go.vel.build/velocity/config"
)

// The SQLSTATE codes it looks for:
// postgresql.org/docs/current/errcodes-appendix.html
const (
	missing   = "3D000"
	duplicate = "42P04"
	unique    = "23505"
)

// result is what it prints; createDatabase in the installer reads it.
type result struct {
	// State is made, there, elsewhere or failed, or "" when it cannot tell.
	State string
	// Name is the database, and Host, Port and User what DB_URL connects as.
	// With elsewhere, Host is the first that is not on this machine.
	Name, Host, User string
	Port             uint16
	// Error is why it failed.
	Error string
}

// main prints the result.
func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	r := run(ctx)
	fmt.Printf("%q %q %q %q %d %q\n", r.State, r.Name, r.Host, r.User, r.Port, r.Error)
}

// run makes the database if it is missing.
func run(ctx context.Context) result {
	// Read DB_URL as the app does. db migrate reports a bad one. It is a plain
	// string, as every framework commit an app may use reads one, and it is
	// never printed.
	settings, err := config.Load[struct {
		DBURL string `env:"DB_URL"`
	}]()
	if err != nil {
		return result{}
	}

	cfg, err := pgx.ParseConfig(settings.DBURL)
	if err != nil {
		return result{}
	}

	// Postgres takes the user's name for a database without one.
	if cfg.Database == "" {
		cfg.Database = cfg.User
	}

	res := result{Name: cfg.Database, Host: cfg.Host, Port: cfg.Port, User: cfg.User}

	// Go on only when the server says the database is missing.
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err == nil {
		_ = conn.Close(ctx)
		res.State = "there"
		return res
	}

	if code(err) != missing {
		return result{}
	}

	if host, port := elsewhere(ctx, cfg); host != "" {
		res.State, res.Host, res.Port = "elsewhere", host, port
		return res
	}

	// Connect to a database every server has, as createdb does.
	for _, name := range []string{"postgres", "template1"} {
		admin := cfg.Copy()
		admin.Database = name
		if conn, err = pgx.ConnectConfig(ctx, admin); code(err) != missing {
			break
		}
	}

	if err != nil {
		return failed(res, err)
	}

	defer conn.Close(ctx)

	// Make it. Another program may have been first.
	_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{cfg.Database}.Sanitize())
	switch c := code(err); {
	case err == nil:
		res.State = "made"
	case c == duplicate || c == unique:
		res.State = "there"
	default:
		return failed(res, err)
	}

	return res
}

// code returns the SQLSTATE of err, or "" for an error of another kind.
func code(err error) string {
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		return e.Code
	}

	return ""
}

// failed returns res with why: the server's own words when it said why.
func failed(res result, err error) result {
	res.State, res.Error = "failed", err.Error()
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		res.Error = e.Message
	}

	return res
}

// elsewhere returns the first server cfg may connect to that is not on this
// machine, or "". A socket is on it, and so is a name or an address that
// leads to loopback alone.
func elsewhere(ctx context.Context, cfg *pgx.ConnConfig) (string, uint16) {
	servers := []*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port}}
	for _, s := range append(servers, cfg.Fallbacks...) {
		if filepath.IsAbs(s.Host) {
			continue
		}

		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", s.Host)
		outside := func(ip netip.Addr) bool { return !ip.Unmap().IsLoopback() }
		if err != nil || len(ips) == 0 || slices.ContainsFunc(ips, outside) {
			return s.Host, s.Port
		}
	}

	return "", 0
}
