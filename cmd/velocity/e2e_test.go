package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/velocitykode/prism"
)

// TestApp makes real apps from the template VELOCITY_TEST_TEMPLATE names,
// with the real tools: vets each, checks its TypeScript, starts it on a free
// port and signs up. The s3 app reaches no bucket.
func TestApp(t *testing.T) {
	template := os.Getenv("VELOCITY_TEST_TEMPLATE")
	if template == "" || testing.Short() {
		t.Skip("set VELOCITY_TEST_TEMPLATE to a template repo to make real apps")
	}

	for name, picks := range map[string][]string{
		"first":  {"--db", "sqlite", "--cache", "memory", "--storage", "local"},
		"second": {"--db", "sqlite", "--cache", "memory", "--storage", "s3", "--session", "file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			// Make the app.
			var out lockedBuffer
			args := append([]string{"new", "e2e", "--no-start", "--template", template}, picks...)
			if err := run(t.Context(), args, newStdio(nil, &out, &out)); err != nil || !strings.Contains(out.String(), "e2e is ready") {
				t.Fatalf("run = %v\n%s", err, out.String())
			}

			// Check its Go and TypeScript.
			dir, _ := filepath.Abs("e2e")
			for _, argv := range [][]string{{"go", "vet", "-p", "4", "./..."}, {"bun", "run", "check"}} {
				cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
				cmd.Dir = dir
				if got, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v\n%s", strings.Join(argv, " "), err, got)
				}
			}

			env := readAll(t, dir, ".env")
			signUp(t, dir)

			// The app ran on the key the installer wrote.
			if got := readAll(t, dir, ".env"); got != env {
				t.Error(".env changed while the app ran")
			}
		})
	}
}

// signUp starts the app in dir on a free port, makes an account and opens
// its dashboard. The app stops when the test ends.
func signUp(t *testing.T, dir string) {
	t.Helper()

	// Find a free port, then start the app on it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	_ = ln.Close()

	var logs lockedBuffer
	cmd := exec.Command("./e2e")
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, &logs, &logs
	cmd.Env = append(os.Environ(), "APP_ADDR="+addr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	defer func() { _, _ = cmd.Process.Kill(), cmd.Wait() }()

	// Wait for its own line, not for any answer on the port.
	for begin := time.Now(); !strings.Contains(logs.String(), "msg=listening addr="+addr); {
		if time.Since(begin) > 15*time.Second {
			t.Fatalf("the app does not listen:\n%s", logs.String())
		}

		time.Sleep(20 * time.Millisecond)
	}

	// Sign up; the redirect ends at the dashboard.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 15 * time.Second}
	body := `{"name":"Ada","email":"ada@example.com","password":"correct-horse-1","password_confirmation":"correct-horse-1"}`
	resp, err := client.Post(fmt.Sprintf("http://%s/register", addr), "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/dashboard" {
		t.Errorf("sign up ended at %s with %d:\n%s", resp.Request.URL, resp.StatusCode, logs.String())
	}
}

// TestAppHidesPassword makes a real Postgres app with a password in DB_URL
// that cannot connect or be read, and checks that no output or error has the
// password, as written or decoded.
func TestAppHidesPassword(t *testing.T) {
	template := os.Getenv("VELOCITY_TEST_TEMPLATE")
	if template == "" || testing.Short() {
		t.Skip("set VELOCITY_TEST_TEMPLATE to a template repo to make real apps")
	}

	// Close a port, so the connection is refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	_ = ln.Close()

	for _, tt := range []struct{ name, url, want string }{
		{"refused", "postgres://ada:hunter2%21pass@" + addr + "/shop", "connection refused"},
		{"bad escape", "postgres://ada:hunter2%zzpass@" + addr + "/shop", "invalid percent-encoded token"},
		{"bad scheme", "postgre://ada:hunter2%21pass@" + addr + "/shop", "invalid value"},
	} {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s verbose=%v", tt.name, verbose), func(t *testing.T) {
				t.Chdir(t.TempDir())
				t.Setenv("DB_URL", tt.url)
				args := []string{"new", "e2e", "--db", "postgres", "--cache", "memory", "--template", template}
				if verbose {
					args = append(args, "--verbose")
				}

				// A failed migrate keeps the app and exits 1.
				var out lockedBuffer
				err := run(t.Context(), args, newStdio(nil, &out, &out))
				if exitCode(err) != 1 || !strings.Contains(out.String(), tt.want) {
					t.Fatalf("run = %v, want %q in\n%s", err, tt.want, out.String())
				}

				if strings.Contains(out.String(), "/.env") {
					t.Errorf("DB_URL is set, so .env does not count:\n%s", out.String())
				}

				if strings.Contains(out.String(), "hunter2") {
					t.Errorf("the password is in\n%s", out.String())
				}
			})
		}
	}
}

// apiTemplate returns the template to make real APIs from, or skips t.
func apiTemplate(t *testing.T) string {
	t.Helper()
	template := os.Getenv("VELOCITY_TEST_API_TEMPLATE")
	if template == "" || testing.Short() {
		t.Skip("set VELOCITY_TEST_API_TEMPLATE to the API template repo to make real APIs")
	}

	return template
}

// TestAPI makes a real API on an empty SQLite and lets velocity start it,
// asks what it answers, then stops it with Ctrl+C.
func TestAPI(t *testing.T) {
	template := apiTemplate(t)
	t.Chdir(t.TempDir())
	t.Setenv("APP_ADDR", closedAddr(t))

	// The app must read DB_URL from its .env; an empty one would hide it.
	t.Setenv("DB_URL", "")
	if err := os.Unsetenv("DB_URL"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	var out lockedBuffer
	ended := make(chan error, 1)
	go func() {
		ended <- run(ctx, []string{"new", "e2e", "--api", "--db", "sqlite", "--cache", "memory", "--template", template}, newStdio(nil, &out, &out))
	}()

	// The address it prints answers.
	url := appURL(os.Getenv("APP_ADDR"))
	if !strings.Contains(waitFor(t, &out, "msg=listening"), url+"/health\n") {
		t.Errorf("no health address in\n%s", out.String())
	}

	checkAPI(t, url)
	cancel(&prism.SignalError{Signal: syscall.SIGINT})
	if err := <-ended; exitCode(err) != 130 || taken(t.Context(), os.Getenv("APP_ADDR")) {
		t.Errorf("run = %v\n%s", err, out.String())
	}

	// It is as clean as the template, and no page came along.
	vet := exec.CommandContext(t.Context(), "go", "vet", "-p", "4", "./...")
	vet.Dir = "e2e"
	if got, err := vet.CombinedOutput(); err != nil {
		t.Errorf("go vet: %v\n%s", err, got)
	}

	for _, name := range []string{"package.json", "node_modules", "public"} {
		if _, err := os.Lstat(filepath.Join("e2e", name)); !os.IsNotExist(err) {
			t.Errorf("the API has %s: %v", name, err)
		}
	}
}

// TestAPIPostgres makes a real API whose Postgres database is missing, then
// runs the start command it prints and opens the address it ends with.
func TestAPIPostgres(t *testing.T) {
	template, pg := apiTemplate(t), startPostgres(t)
	t.Chdir(t.TempDir())
	t.Setenv("DB_URL", pg.url("ada", "fedev_api"))
	t.Setenv("APP_ADDR", closedAddr(t))

	var out lockedBuffer
	err := run(t.Context(), []string{"new", "e2e", "--api", "--db", "postgres", "--cache", "memory", "--no-start", "--template", template}, newStdio(nil, &out, &out))
	if err != nil || !strings.Contains(out.String(), "made fedev_api\n") || strings.Contains(out.String(), "hunter2") {
		t.Fatalf("run = %v\n%s", err, out.String())
	}

	// The template has no migration, so db migrate makes one table, its own.
	if got := pg.query("fedev_api", "SELECT count(*) FROM pg_tables WHERE schemaname = 'public'"); got != "1" {
		t.Errorf("tables = %s", got)
	}

	// Run the command as a user pastes it.
	_, line, _ := strings.Cut(out.String(), "\n    cd ")
	line, _, _ = strings.Cut(line, "\n")

	var logs lockedBuffer
	cmd := exec.Command("sh", "-c", "cd "+line)
	cmd.Stdout, cmd.Stderr = &logs, &logs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	defer func() {
		killGroup(cmd)
		_ = cmd.Wait()
	}()

	waitFor(t, &logs, "msg=listening")
	base, ok := strings.CutSuffix(lastLine(out.String()), "/health")
	if !ok {
		t.Fatalf("last line = %q", lastLine(out.String()))
	}

	checkAPI(t, base)
}

// waitFor returns out once it holds want, and fails t after a minute.
func waitFor(t *testing.T, out *lockedBuffer, want string) string {
	t.Helper()
	for begin := time.Now(); !strings.Contains(out.String(), want); time.Sleep(20 * time.Millisecond) {
		if time.Since(begin) > time.Minute {
			t.Fatalf("no %q in\n%s", want, out.String())
		}
	}

	return out.String()
}

// checkAPI asks the API at base for its health and for what it does not
// have, as a browser would: each answer is JSON, and an error has the one
// shape and names no version, address or setting.
func checkAPI(t *testing.T, base string) {
	t.Helper()
	client := &http.Client{Timeout: 15 * time.Second}
	for _, tt := range []struct {
		method, path string
		status       int
		kind, body   string
	}{
		{"GET", "/health", 200, "application/json", `{"status":"ok"}`},
		{"GET", "/api/health", 200, "application/json", `{"status":"ok"}`},
		{"GET", "/", 404, "application/problem+json", `"class":"not found"`},
		{"GET", "/api/nope", 404, "application/problem+json", `"class":"not found"`},
		{"POST", "/health", 405, "application/problem+json", `"class":"method not allowed"`},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tt.method, base+tt.path, nil)
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Accept", "text/html")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		got := strings.TrimSpace(string(body))
		if resp.StatusCode != tt.status || resp.Header.Get("Content-Type") != tt.kind || !strings.Contains(got, tt.body) || tt.status == 200 && got != tt.body {
			t.Errorf("%s %s = %d %s %s", tt.method, tt.path, resp.StatusCode, resp.Header.Get("Content-Type"), got)
		}
	}
}
