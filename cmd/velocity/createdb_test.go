package main

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// adminPassword is the password of the test server's owner. A run must not
// show it.
const adminPassword = "hunter2!pass"

// server is a Postgres server of the test's own, so no test touches a
// database of the user's. It wants a password on TCP and none on its socket.
type server struct {
	t *testing.T
	// addr is its host and port, and socket the folder of its socket.
	addr, socket string
	// start starts it and waits until it answers; it ends with the test.
	start func()
}

// startPostgres starts a server that ends with the test, or skips t without
// Postgres on PATH.
func startPostgres(t *testing.T) server {
	t.Helper()
	s := newPostgres(t)
	s.start()

	return s
}

// newPostgres makes a server that is not started yet, or skips t without
// Postgres on PATH.
func newPostgres(t *testing.T) server {
	t.Helper()
	for _, tool := range []string{"initdb", "postgres", "psql"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs Postgres on PATH: " + err.Error())
		}
	}

	// Keep the path short: a socket's may take about 100 bytes.
	dir, err := os.MkdirTemp("/tmp", "velocity-pg-")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	pass := filepath.Join(dir, "pass")
	if err := os.WriteFile(pass, []byte(adminPassword), 0o600); err != nil {
		t.Fatal(err)
	}

	data := filepath.Join(dir, "data")
	if out, err := exec.Command("initdb", "-D", data, "-U", "ada", "--pwfile", pass, "--auth-host=scram-sha-256", "--auth-local=trust", "-E", "UTF8", "--no-sync").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}

	// Give it a free port.
	s := server{t: t, addr: closedAddr(t), socket: dir}
	_, p, _ := net.SplitHostPort(s.addr)
	s.start = func() {
		var logs lockedBuffer
		cmd := exec.Command("postgres", "-D", data, "-p", p, "-c", "listen_addresses=127.0.0.1", "-k", dir, "-c", "fsync=off")
		cmd.Stdout, cmd.Stderr = &logs, &logs
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			_ = cmd.Process.Signal(syscall.SIGINT)
			_ = cmd.Wait()
		})

		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if _, err := s.try("postgres", "SELECT 1"); err == nil {
				return
			}

			if time.Now().After(end) {
				t.Fatalf("Postgres does not answer:\n%s", logs.String())
			}
		}
	}

	return s
}

// closedAddr returns an address of this machine nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	return ln.Addr().String()
}

// try runs sql in database and returns what it gives.
func (s server) try(database, sql string) (string, error) {
	_, p, _ := net.SplitHostPort(s.addr)
	out, err := exec.Command("psql", "-X", "-h", s.socket, "-p", p, "-U", "ada", "-d", database, "-v", "ON_ERROR_STOP=1", "-tAc", sql).CombinedOutput()

	return strings.TrimSpace(string(out)), err
}

// query is try that must work.
func (s server) query(database, sql string) string {
	s.t.Helper()
	out, err := s.try(database, sql)
	if err != nil {
		s.t.Errorf("%s: %v\n%s", sql, err, out)
	}

	return out
}

// url returns the DB_URL of database for user, whose password is the
// owner's.
func (s server) url(user, database string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(user, adminPassword), Host: s.addr, Path: "/" + database, RawQuery: "sslmode=disable"}

	return u.String()
}

// realTemplate returns the template to make real apps from, or skips t.
func realTemplate(t *testing.T) string {
	t.Helper()
	template := os.Getenv("VELOCITY_TEST_TEMPLATE")
	if template == "" || testing.Short() {
		t.Skip("set VELOCITY_TEST_TEMPLATE to a template repo to make real apps")
	}

	return template
}

// newReal makes the app e2e with Postgres at url in a new folder, and checks
// that it exits with code and that no line shows the password.
func newReal(t *testing.T, template, url string, code int) string {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("DB_URL", url)

	var out lockedBuffer
	if err := run(t.Context(), []string{"new", "e2e", "--db", "postgres", "--cache", "memory", "--no-start", "--template", template}, newStdio(nil, &out, &out)); exitCode(err) != code {
		t.Fatalf("run = %v, want exit %d\n%s", err, code, out.String())
	}

	if strings.Contains(out.String(), "hunter2") {
		t.Errorf("the password is in\n%s", out.String())
	}

	return out.String()
}

// TestAppCreatesDatabase makes real apps on a server of its own and checks
// when a missing database is made, and that no other is touched.
func TestAppCreatesDatabase(t *testing.T) {
	template, pg := realTemplate(t), startPostgres(t)
	const users = "SELECT count(*) FROM users"

	t.Run("made and migrated", func(t *testing.T) {
		out := newReal(t, template, pg.url("ada", "fedev-shop"), 0)
		if strings.Count(out, "made fedev-shop") != 1 || strings.Contains(out, "✗") || !strings.Contains(out, "e2e is ready.") {
			t.Errorf("output =\n%s", out)
		}

		if got := pg.query("fedev-shop", users); got != "0" {
			t.Errorf("users = %s", got)
		}
	})

	t.Run("by socket", func(t *testing.T) {
		_, p, _ := net.SplitHostPort(pg.addr)
		out := newReal(t, template, "postgres:///fedev_socket?user=ada&host="+url.QueryEscape(pg.socket)+"&port="+p, 0)
		if !strings.Contains(out, "made fedev_socket") || pg.query("fedev_socket", users) != "0" {
			t.Errorf("output =\n%s", out)
		}
	})

	t.Run("one that is there stays", func(t *testing.T) {
		pg.query("fedev-shop", "INSERT INTO users (name, email, password_hash, created_at) VALUES ('Ada', 'ada@example.com', 'x', now())")
		out := newReal(t, template, pg.url("ada", "fedev-shop"), 0)
		if strings.Contains(out, "made ") || pg.query("fedev-shop", users) != "1" {
			t.Errorf("users = %s, output =\n%s", pg.query("fedev-shop", users), out)
		}
	})

	t.Run("one that cannot be migrated stays", func(t *testing.T) {
		pg.query("postgres", "CREATE DATABASE fedev_full")
		pg.query("fedev_full", "CREATE TABLE users (note text)")
		pg.query("fedev_full", "INSERT INTO users VALUES ('mine')")
		out := newReal(t, template, pg.url("ada", "fedev_full"), 1)
		if !strings.Contains(out, "✗ db migrate") || pg.query("fedev_full", "SELECT note FROM users") != "mine" {
			t.Errorf("output =\n%s", out)
		}
	})

	t.Run("no permission", func(t *testing.T) {
		pg.query("postgres", "CREATE ROLE bob LOGIN PASSWORD '"+adminPassword+"'")
		out := newReal(t, template, pg.url("bob", "fedev_denied"), 1)
		for _, want := range []string{"permission denied to create database", " fedev_denied\n", "cd e2e && ./e2e db migrate", "set up but not started"} {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in\n%s", want, out)
			}
		}

		if got := pg.query("postgres", "SELECT count(*) FROM pg_database WHERE datname = 'fedev_denied'"); got != "0" {
			t.Error("it was made")
		}
	})

	t.Run("wrong password", func(t *testing.T) {
		out := newReal(t, template, strings.Replace(pg.url("ada", "fedev_wrong"), "hunter2", "hunter22", 1), 1)
		if !strings.Contains(out, "password authentication failed") || strings.Contains(out, "made ") {
			t.Errorf("output =\n%s", out)
		}
	})

	t.Run("on another machine", func(t *testing.T) {
		// The machine's own address on its network is not loopback, so it
		// stands for another host; send it to the test server.
		ip := outsideIP(t)
		_, p, _ := net.SplitHostPort(pg.addr)
		ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		go proxy(ln, net.JoinHostPort("127.0.0.1", p))
		_, far, _ := net.SplitHostPort(ln.Addr().String())
		out := newReal(t, template, strings.Replace(pg.url("ada", "fedev_far"), pg.addr, ln.Addr().String(), 1), 1)
		for _, want := range []string{"The database fedev_far does not exist", ip + " is not", "createdb -h " + ip + " -p " + far + " -U ada fedev_far\n", "cd e2e && ./e2e db migrate"} {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in\n%s", want, out)
			}
		}

		if got := pg.query("postgres", "SELECT count(*) FROM pg_database WHERE datname = 'fedev_far'"); got != "0" {
			t.Error("it was made")
		}

		// Of two servers, the one elsewhere is named.
		both := strings.Replace(pg.url("ada", "fedev_both"), pg.addr, pg.addr+","+ln.Addr().String(), 1)
		out = newReal(t, template, both, 1)
		if !strings.Contains(out, ip+" is not") || !strings.Contains(out, "createdb -h "+ip+" -p "+far+" -U ada fedev_both\n") {
			t.Errorf("two servers:\n%s", out)
		}

		if got := pg.query("postgres", "SELECT count(*) FROM pg_database WHERE datname = 'fedev_both'"); got != "0" {
			t.Error("it was made for two servers")
		}
	})

	t.Run("no name", func(t *testing.T) {
		// Postgres takes the user's name then.
		pg.query("postgres", "CREATE ROLE weak LOGIN PASSWORD '"+adminPassword+"'")
		out := newReal(t, template, pg.url("weak", ""), 1)
		if !strings.Contains(out, "could not make the database weak: permission denied") || !strings.Contains(out, " weak\n") {
			t.Errorf("output =\n%s", out)
		}

		if out := newReal(t, template, pg.url("ada", ""), 0); !strings.Contains(out, "made ada\n") || pg.query("ada", users) != "0" {
			t.Errorf("output =\n%s", out)
		}
	})
}

// outsideIP returns an address of this machine that is not loopback.
func outsideIP(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}

	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP.String()
		}
	}

	t.Skip("this machine has no network address")

	return ""
}

// proxy passes each connection to ln on to addr until ln closes.
func proxy(ln net.Listener, addr string) {
	for {
		in, err := ln.Accept()
		if err != nil {
			return
		}

		out, err := net.Dial("tcp", addr)
		if err != nil {
			_ = in.Close()
			continue
		}

		for _, pair := range [][2]net.Conn{{in, out}, {out, in}} {
			go func() {
				_, _ = pair[0].(*net.TCPConn).ReadFrom(pair[1])
				_ = pair[0].Close()
			}()
		}
	}
}

// TestDBName checks that no app gets one of the databases a server comes
// with.
func TestDBName(t *testing.T) {
	for name, want := range map[string]string{"my-shop": "my_shop", "select": "select", "postgres": "postgres_app", "template0": "template0_app", "template1": "template1_app"} {
		if got := dbName(name); got != want {
			t.Errorf("dbName(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestHintsKeepSettings checks that the commands velocity prints carry the
// settings its own run was given.
func TestHintsKeepSettings(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	addr := freeAddr(t.Context(), ":4600")
	t.Setenv("APP_ADDR", addr)
	for _, fail := range []string{"", "shop db migrate", "go build"} {
		t.Chdir(t.TempDir())
		t.Setenv("FAIL", fail)

		var out lockedBuffer
		_ = run(t.Context(), append(flags, "--no-start", "--template", tpl), newStdio(nil, &out, &out))
		want := "    cd shop && APP_ADDR=" + addr + " ./shop\n"
		switch fail {
		case "go build":
			want = "    APP_ADDR=" + addr + " velocity new shop "
		case "shop db migrate":
			// The command before it has gone to the folder.
			want = "    APP_ADDR=" + addr + " ./shop\n"
		}

		if fail != "go build" && lastLine(out.String()) != appURL(addr) {
			t.Errorf("FAIL=%q: last line = %q", fail, lastLine(out.String()))
		}

		if !strings.Contains(out.String(), want) {
			t.Errorf("FAIL=%q: no %q in\n%s", fail, want, out.String())
		}
	}
}

// TestCreateDatabase checks, with stand-ins, that the program that makes the
// database runs only when Postgres says it is missing, that db migrate runs
// again after it, and what is said when it fails.
func TestCreateDatabase(t *testing.T) {
	tpl, log := fakeTemplate(t), fakeTools(t)
	for _, tt := range []struct {
		name, say, program string
		// ran is what ran after the final build.
		ran, want string
	}{
		{"made", "FATAL: database \"shop\" does not exist (SQLSTATE 3D000)", `touch "$LOG.ok"; echo '"made" "shop" "" "" 0 ""'`, "migrate create migrate", "database       made shop\n"},
		{"another language", "FATAL: Datenbank existiert nicht (SQLSTATE 3D000)", `touch "$LOG.ok"; echo '"made" "shop" "" "" 0 ""'`, "migrate create migrate", "database       made shop\n"},
		{"there by now", "(SQLSTATE 3D000)", `touch "$LOG.ok"; echo '"there" "shop" "" "" 0 ""'`, "migrate create migrate", "shop is ready."},
		{"server down", "connect: connection refused", "", "migrate", "Nothing answers at the database address."},
		{"failed", "(SQLSTATE 3D000)", `echo '"failed" "shop" "/tmp" "ada" 5432 "no room"'`, "migrate create", "could not make the database shop: no room."},
		{"program broken", "database \"shop\" does not exist (SQLSTATE 3D000)", "echo oops; exit 1", "migrate create", "    createdb -h 127.0.0.1 -p 5432 shop\n"},
	} {
		t.Chdir(t.TempDir())
		_ = os.Remove(log)
		_ = os.Remove(log + ".ok")
		t.Setenv("FAIL", "shop db migrate")
		t.Setenv("SAY", tt.say)
		t.Setenv("RUN", tt.program)

		var out lockedBuffer
		if err := run(t.Context(), append(flags, "--no-start", "--template", tpl), newStdio(nil, &out, &out)); (err != nil) != strings.Contains(out.String(), "✗") {
			t.Errorf("%s: run = %v", tt.name, err)
		}

		var ran []string
		for line := range strings.Lines(readAll(t, filepath.Dir(log), filepath.Base(log))) {
			switch {
			case strings.HasPrefix(line, "shop db migrate"):
				ran = append(ran, "migrate")
			case strings.HasPrefix(line, "go run "):
				ran = append(ran, "create")
			}
		}

		if got := strings.Join(ran, " "); got != tt.ran || !strings.Contains(out.String(), tt.want) {
			t.Errorf("%s: ran %q, want %q, and %q in\n%s", tt.name, got, tt.ran, tt.want, out.String())
		}
	}
}

// TestCreateFirst checks what a run that ended early says about the
// database, and that it shows no password.
func TestCreateFirst(t *testing.T) {
	const unknown = "Make the database DB_URL names, if it is not there yet."
	for _, tt := range []struct{ driver, url, want string }{
		{"sqlite", "", ""},
		{"postgres", "", "createdb -h 127.0.0.1 -p 5432 my_shop"},
		{"postgres", "postgres://ada:hunter2@db.example.com/My%20Shop", "createdb -h db.example.com -U ada 'My Shop'"},
		{"postgres", "postgres://ada:hunter2@[::1]:5433/shop?sslmode=disable", "createdb -h ::1 -p 5433 -U ada shop"},
		{"postgres", "postgres://ada:hunter2@a:1,b:2/shop", unknown},
		{"postgres", "postgres:///shop?host=/tmp&password=hunter2", unknown},
		{"postgres", "postgres://ada:hunter2@a/", unknown},
		{"postgres", "postgres://ada:hunter2%zz@a/shop", unknown},
		{"postgres", "host=a password=hunter2 dbname=shop", unknown},
	} {
		t.Setenv("DB_URL", tt.url)
		got := createFirst(options{name: "my-shop", drivers: map[string]string{"db": tt.driver}})
		if !strings.HasSuffix(got, tt.want) || (got == "") != (tt.want == "") || strings.Contains(got, "hunter2") {
			t.Errorf("%s %q: %q, want %q", tt.driver, tt.url, got, tt.want)
		}

		// A server that is not known gets no createdb: it could reach another.
		if text := fix(false, `database "shop" does not exist`, options{name: "my-shop", drivers: map[string]string{"db": tt.driver}}, created{}, "true"); tt.want == unknown && strings.Contains(text, "createdb") {
			t.Errorf("%q:\n%s", tt.url, text)
		}
	}
}

// TestPrintedCreatedb runs the createdb command of each place that prints one
// and checks that it makes the database, whatever its name.
func TestPrintedCreatedb(t *testing.T) {
	pg := startPostgres(t)
	host, port, _ := net.SplitHostPort(pg.addr)
	n, _ := strconv.ParseUint(port, 10, 16)
	for key, v := range map[string]string{"PGHOST": host, "PGPORT": port, "PGUSER": "ada", "PGPASSWORD": adminPassword} {
		t.Setenv(key, v)
	}

	opts := options{name: "shop", drivers: map[string]string{"db": "postgres"}}
	for _, name := range []string{"fedev", "-fedev", "--help", "-it's $HOME"} {
		t.Setenv("DB_URL", pg.url("ada", name))
		c := created{Name: name, Host: host, User: "ada", Port: uint16(n)}
		failed, elsewhere := c, c
		failed.State, elsewhere.State = "failed", "elsewhere"
		for place, text := range map[string]string{
			"stopped":   fix(true, "", opts, created{}, "true"),
			"down":      fix(false, "connection refused", opts, created{}, "true"),
			"failed":    fix(false, "", opts, failed, "true"),
			"elsewhere": fix(false, "", opts, elsewhere, "true"),
			"unknown":   fix(false, `database "`+name+`" does not exist`, opts, created{}, "true"),
			"cause":     fix(false, "", opts, created{}, "true"),
		} {
			_, line, found := strings.Cut(text, "\n  createdb ")
			line, _, _ = strings.Cut(line, "\n")
			if !found {
				t.Errorf("%s %q: no createdb in\n%s", place, name, text)
				continue
			}

			if out, err := exec.Command("sh", "-c", "createdb "+line).CombinedOutput(); err != nil {
				t.Errorf("%s: createdb %s: %v\n%s", place, line, err, out)
				continue
			}

			// It is gone before the next place makes it; a name that was not
			// made fails here.
			pg.query("postgres", `DROP DATABASE "`+name+`"`)
		}
	}
}

// TestCreateDatabaseNames makes a database for each odd name on a server of
// the test's own, twice, and one two programs make at once.
func TestCreateDatabaseNames(t *testing.T) {
	template, pg := realTemplate(t), startPostgres(t)
	newReal(t, template, pg.url("ada", "fedev"), 0)
	dir, err := filepath.Abs("e2e")
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{dbName("select"), dbName("user"), dbName("a" + strings.Repeat("-b", 31)), "My Shop", `it's "x"; DROP DATABASE fedev`} {
		t.Setenv("DB_URL", pg.url("ada", name))
		for _, want := range []string{"made", "there"} {
			if got := createDatabase(t.Context(), dir); got.State != want || got.Name != name {
				t.Errorf("%q: %+v, want %s", name, got, want)
			}
		}

		if got := pg.query("postgres", "SELECT count(*) FROM pg_database WHERE datname = '"+strings.ReplaceAll(name, "'", "''")+"'"); got != "1" {
			t.Errorf("%q: %s databases", name, got)
		}
	}

	// Two at once: neither fails.
	t.Setenv("DB_URL", pg.url("ada", "fedev_twice"))
	got := make(chan created, 2)
	for range 2 {
		go func() { got <- createDatabase(context.WithoutCancel(t.Context()), dir) }()
	}

	for range 2 {
		if c := <-got; c.State != "made" && c.State != "there" {
			t.Errorf("at once: %+v", c)
		}
	}

	if got := pg.query("fedev", "SELECT count(*) FROM users"); got != "0" {
		t.Errorf("the first database is gone: %s", got)
	}

	// A canceled run makes nothing.
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errors.New("stop"))
	t.Setenv("DB_URL", pg.url("ada", "fedev_canceled"))
	if got := createDatabase(ctx, dir); got.State != "" {
		t.Errorf("canceled: %+v", got)
	}
}
