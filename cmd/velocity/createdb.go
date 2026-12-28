package main

import (
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// makedb is the program that makes a missing database. The app's modules
// have the Postgres driver it needs, so velocity links none.
//
//go:embed makedb/main.go
var makedb []byte

// created is what makedb says it did.
type created struct {
	// State is made; there, when the database is there by now; elsewhere,
	// for a server on another machine; failed; or "" when it cannot tell.
	State string
	// Name is the database, and Host, Port and User what DB_URL connects as.
	// With elsewhere, Host is the first that is not on this machine.
	Name, Host, User string
	Port             uint16
	// Error is why it failed.
	Error string
}

// missingState is the SQLSTATE of a database that is not there. The words
// around it are in the server's language.
const missingState = "SQLSTATE 3D000"

// createDatabase makes the database the app in dir is missing, when the
// server is on this machine. It returns the zero created when makedb did not
// run.
func createDatabase(ctx context.Context, dir string) created {
	// Write the program outside the app; go run in the app's folder finds the
	// app's modules.
	tmp, err := os.MkdirTemp("", "velocity-makedb-")
	if err != nil {
		return created{}
	}
	defer os.RemoveAll(tmp)

	file := filepath.Join(tmp, "main.go")
	if err := os.WriteFile(file, makedb, 0o600); err != nil {
		return created{}
	}

	// Run it. What go says is left out: db migrate has said what is wrong.
	var out lockedBuffer
	if err := runGroup(ctx, command(ctx, dir, &out, io.Discard, "go", "run", file)); err != nil {
		return created{}
	}

	// Read its one line.
	var c created
	if _, err := fmt.Sscanf(out.String(), "%q %q %q %q %d %q\n", &c.State, &c.Name, &c.Host, &c.User, &c.Port, &c.Error); err != nil {
		return created{}
	}

	return c
}

// createCommand returns the createdb command that makes the database name, as
// a shell takes it. An empty host, port or user is left to createdb, and
// without an owner the database is the user's who makes it.
func createCommand(host, port, user, owner, name string) string {
	args := []string{"createdb"}
	for _, f := range [][2]string{{"-h", host}, {"-p", port}, {"-U", user}, {"-O", owner}} {
		if f[1] != "" {
			args = append(args, f[0], quoteShell(f[1]))
		}
	}

	// After -- a name that starts with - is no option.
	if strings.HasPrefix(name, "-") {
		args = append(args, "--")
	}

	return strings.Join(append(args, quoteShell(name)), " ")
}

// advice returns how to make the database by hand, then run todo, or "" when
// c does not know.
func (c created) advice(todo string) string {
	port := ""
	if c.Host != "" {
		port = strconv.Itoa(int(c.Port))
	}

	switch c.State {
	case "elsewhere":
		return "The database " + c.Name + " does not exist. velocity makes one only when the server is on this machine, and " + c.Host + " is not. Make it there, then migrate:\n  " + createCommand(c.Host, port, c.User, "", c.Name) + "\n  " + todo
	case "failed":
		// The app's user must own it to make tables in it.
		return "velocity could not make the database " + c.Name + ": " + c.Error + ". Make it as a user who may, then migrate:\n  " + createCommand(c.Host, port, "", c.User, c.Name) + "\n  " + todo
	}

	return ""
}

// createFirst returns how to make the app's Postgres database, for a run
// that ended before it knew the database is there, or "" for an app without
// one. It never shows DB_URL, which may hold a password.
func createFirst(opts options) string {
	if opts.drivers["db"] != "postgres" {
		return ""
	}

	// Read the address the app connects to. One of another form than
	// postgres://user@host:port/name, or of several servers, is not taken apart.
	u, err := url.Parse(cmp.Or(os.Getenv("DB_URL"), dbURL(dbName(opts.name))))
	if err != nil || u.Hostname() == "" || strings.Contains(u.Host, ",") || len(u.Path) < 2 || slices.ContainsFunc([]string{"host", "port", "user", "dbname", "database"}, u.Query().Has) {
		return "Make the database DB_URL names, if it is not there yet."
	}

	name := u.Path[1:]

	return "Make the database " + name + ", if it is not there yet:\n  " + createCommand(u.Hostname(), u.Port(), u.User.Username(), "", name)
}
