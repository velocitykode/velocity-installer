package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// toolbox puts velocity and stand-ins for git, go and bun first on PATH. Each
// stand-in runs the real tool, unless broke names the command.
type toolbox struct {
	t *testing.T
	// dir holds the stand-ins and the file that says what is broken.
	dir string
}

// newToolbox makes the stand-ins.
func newToolbox(t *testing.T) toolbox {
	t.Helper()
	tb := toolbox{t: t, dir: t.TempDir()}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	scripts := map[string]string{"velocity": "#!/bin/sh\n" + asVelocity + "=1 exec " + quoteShell(self) + " \"$@\"\n"}
	for _, name := range []string{"git", "go", "bun"} {
		tool, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}

		// The file broken has the command, how it breaks and the folder.
		scripts[name] = `#!/bin/sh
if { read -r how; read -r cmd; read -r in; } 2>/dev/null < ` + quoteShell(filepath.Join(tb.dir, "broken")) + `; then
	case "` + name + ` $*" in $cmd) case "$PWD" in $in)
		[ "$how" = hang ] && { touch ` + quoteShell(filepath.Join(tb.dir, "hangs")) + `; sleep 60; }
		echo "broken for the test" >&2
		exit 1 ;;
	esac ;; esac
fi
exec ` + quoteShell(tool) + ` "$@"
`
	}

	for name, text := range scripts {
		if err := os.WriteFile(filepath.Join(tb.dir, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", tb.dir+":"+os.Getenv("PATH"))

	return tb
}

// breaks makes the commands cmd matches fail, or hang, in the folders in
// matches, until mend.
func (tb toolbox) breaks(how, cmd, in string) {
	tb.t.Helper()
	if err := os.WriteFile(filepath.Join(tb.dir, "broken"), []byte(how+"\n"+cmd+"\n"+in+"\n"), 0o600); err != nil {
		tb.t.Fatal(err)
	}
}

// mend lets every command work.
func (tb toolbox) mend() {
	tb.t.Helper()
	if err := os.Remove(filepath.Join(tb.dir, "broken")); err != nil {
		tb.t.Fatal(err)
	}
}

// shell is a script that runs as a user's shell runs what is pasted into it, in a
// process group of its own.
type shell struct {
	cmd   *exec.Cmd
	out   lockedBuffer
	ended chan struct{}
}

// paste starts script.
func paste(t *testing.T, script string) *shell {
	t.Helper()
	sh := &shell{cmd: exec.Command("sh", "-ec", script), ended: make(chan struct{})}
	sh.cmd.Stdout, sh.cmd.Stderr = &sh.out, &sh.out
	sh.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sh.cmd.Start(); err != nil {
		t.Fatal(err)
	}

	go func() {
		_ = sh.cmd.Wait()
		close(sh.ended)
	}()

	t.Cleanup(func() { sh.stop(syscall.SIGKILL) })

	return sh
}

// stop sends sig to the script and what it runs, and waits until it ends.
func (sh *shell) stop(sig syscall.Signal) {
	_ = syscall.Kill(-sh.cmd.Process.Pid, sig)
	<-sh.ended
}

// wait returns what the script printed once ready holds or it ended.
func (sh *shell) wait(t *testing.T, ready func() bool) string {
	t.Helper()
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		select {
		case <-sh.ended:
			return sh.out.String()
		default:
			if ready() {
				return sh.out.String()
			}
		}
	}

	t.Fatalf("it neither ends nor gets ready:\n%s", sh.out.String())

	return ""
}

// printed finds the commands in what velocity prints, and address the
// addresses.
var (
	printed = regexp.MustCompile(`(?m)^    ((?:createdb|cd|velocity|\./|[A-Z_]+=).*)$`)
	address = regexp.MustCompile(`(?m)^  (http://\S+)$`)
)

// TestPrintedCommands makes a real app fail in each way that ends with
// commands for the user. Once the cause is gone it runs exactly those, in one
// shell and from the same folder, and checks that the app answers at the
// address it names.
func TestPrintedCommands(t *testing.T) {
	react, api, pg := realTemplate(t), apiTemplate(t), newPostgres(t)
	t.Setenv("PGPASSWORD", adminPassword)
	pg.start()
	pg.query("postgres", "CREATE ROLE bob LOGIN PASSWORD '"+adminPassword+"'")
	pg.query("postgres", "CREATE ROLE carl LOGIN CREATEDB PASSWORD 'other'")

	// The private folder has -new- in its name, the app's own has not.
	const private, own = "*/.e2e-new-*", "*/e2e"
	fails := func(cmd, in string) func(*testing.T, toolbox) func() {
		return func(_ *testing.T, tb toolbox) func() {
			tb.breaks("fail", cmd, in)
			return tb.mend
		}
	}

	stops := func(cmd, in string) func(*testing.T, toolbox) func() {
		return func(_ *testing.T, tb toolbox) func() {
			tb.breaks("hang", cmd, in)
			return tb.mend
		}
	}

	for _, tt := range []struct {
		name, db string
		react    bool
		// url is DB_URL; without one the app reads its .env.
		url string
		// cause makes velocity fail and returns what takes the cause away,
		// or nil when it stays.
		cause func(t *testing.T, tb toolbox) func()
		// ends is set for a cause that ends the app after it started.
		ends bool
		want string
	}{
		{name: "download", db: "sqlite", cause: unpublished(api), want: "Check the network first."},
		{name: "git init", db: "sqlite", cause: fails("git * init *", private), want: "could not make the app's repository"},
		{name: "go mod tidy", db: "sqlite", cause: fails("go mod tidy", private), want: "could not get the app's modules"},
		{name: "bun install", db: "sqlite", react: true, cause: fails("bun install", private), want: "could not get the frontend's packages"},
		{name: "bun run build", db: "sqlite", react: true, cause: fails("bun run build", private), want: "frontend does not build"},
		{name: "go build", db: "sqlite", cause: fails("go build *", private), want: "does not compile"},
		{name: "stopped in a step", db: "sqlite", cause: stops("go mod tidy", private), want: "Run it again with:"},
		{name: "final build", db: "sqlite", cause: fails("go build *", own), want: "Fix the cause above"},
		{name: "final build, Postgres", db: "postgres", url: pg.url("ada", "fedev_build"), cause: fails("go build *", own), want: "Fix the cause above"},
		{name: "stopped at the end", db: "sqlite", cause: stops("go build *", own), want: "inish the setup with:"},
		{name: "stopped at the end, Postgres", db: "postgres", url: pg.url("ada", "fedev_stop"), cause: stops("go build *", own), want: "inish the setup with:"},
		{name: "SQLite file", db: "sqlite", url: "sqlite://data/app.db", cause: func(t *testing.T, _ toolbox) func() {
			return func() {
				if err := os.MkdirAll("e2e/data", 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}, want: "Fix the cause above"},
		{name: "server down", db: "postgres", url: "down", want: "Nothing answers at the database address."},
		{name: "stopped in db migrate", db: "postgres", url: "silent", want: "inish the setup with:"},
		{name: "wrong password", db: "postgres", url: pg.url("carl", "fedev_carl"), cause: func(*testing.T, toolbox) func() {
			return func() { pg.query("postgres", "ALTER ROLE carl PASSWORD '"+adminPassword+"'") }
		}, want: "password authentication failed"},
		{name: "may not make it", db: "postgres", url: pg.url("bob", "fedev_bob"), cause: func(t *testing.T, _ toolbox) func() {
			return func() { t.Setenv("PGUSER", "ada") }
		}, want: "Make it as a user who may"},
		{name: "server elsewhere", db: "postgres", url: "far", want: "only when the server is on this machine"},
		{name: "database not made", db: "postgres", url: pg.url("ada", "fedev_unknown"), cause: fails("go run *", own), want: "does not exist"},
		{name: "address taken", db: "sqlite", cause: func(t *testing.T, _ toolbox) func() {
			ln, err := net.Listen("tcp", os.Getenv("APP_ADDR"))
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { _ = ln.Close() })

			return nil
		}, want: "another program answers"},
		{name: "app ended", db: "sqlite", ends: true, want: "set up but stopped"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("APP_ADDR", closedAddr(t))
			tb := newToolbox(t)

			// Point the app at its database.
			var mend func()
			switch tt.url {
			case "":
				unsetenv(t, "DB_URL")
			case "down":
				late := newPostgres(t)
				t.Setenv("DB_URL", late.url("ada", "fedev_down"))
				mend = late.start
			case "silent":
				late := newPostgres(t)
				t.Setenv("DB_URL", late.url("ada", "fedev_silent"))
				quiet := silentServer(t, late.addr, filepath.Join(tb.dir, "hangs"))
				mend = func() {
					quiet()
					late.start()
				}
			case "far":
				t.Setenv("DB_URL", strings.Replace(pg.url("ada", "fedev_far"), pg.addr, farAddr(t, pg.addr), 1))
			default:
				t.Setenv("DB_URL", tt.url)
			}

			// Make it fail.
			if tt.cause != nil {
				mend = tt.cause(t, tb)
			}

			args := []string{"velocity", "new", "e2e", "--api", "--db", tt.db, "--cache", "memory", "--template", api}
			if tt.react {
				args[3], args[9] = "--react", react
			}

			if tt.name == "download" {
				args = args[:8]
			}

			first := paste(t, "exec "+strings.Join(args, " "))
			hangs := filepath.Join(tb.dir, "hangs")
			out := first.wait(t, func() bool {
				_, err := os.Stat(hangs)
				return err == nil || tt.ends && strings.Contains(first.out.String(), "msg=listening")
			})

			switch {
			case tt.ends:
				killChild(t, first.cmd.Process.Pid, "./e2e")
				<-first.ended
				out = first.out.String()
			case strings.Contains(tt.name, "stopped"):
				_ = first.cmd.Process.Signal(syscall.SIGINT)
				<-first.ended
				out = first.out.String()
			}

			if first.cmd.ProcessState.Success() || !strings.Contains(out, tt.want) {
				t.Fatalf("%v, want %q in\n%s", first.cmd.ProcessState, tt.want, out)
			}

			// Take the cause away, then run what it says, all in one shell.
			if mend != nil {
				mend()
			}

			var cmds []string
			for _, m := range printed.FindAllStringSubmatch(out, -1) {
				cmds = append(cmds, m[1])
			}

			if len(cmds) == 0 {
				t.Fatalf("no command in\n%s", out)
			}

			second := paste(t, strings.Join(cmds, "\n"))
			got := second.wait(t, func() bool { return strings.Contains(second.out.String(), "msg=listening") })
			if !strings.Contains(got, "msg=listening") {
				t.Fatalf("%q end with %v:\n%s\nafter\n%s", cmds, second.cmd.ProcessState, got, out)
			}

			// The address is the last one named: by the run that starts the app,
			// else by the one that failed.
			urls := address.FindAllStringSubmatch(out+"\n"+got, -1)
			if len(urls) == 0 {
				t.Fatalf("no address in\n%s\n%s", out, got)
			}

			url := urls[len(urls)-1][1]
			resp, err := http.Get(url)
			if err != nil {
				t.Fatalf("%s: %v", url, err)
			}
			defer resp.Body.Close()

			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || !tt.react && strings.TrimSpace(string(body)) != `{"status":"ok"}` {
				t.Errorf("%s = %d %s", url, resp.StatusCode, body)
			}

			second.stop(syscall.SIGINT)
		})
	}
}

// unpublished lets velocity look for its templates where there are none, and
// publishes template there to take that away.
func unpublished(template string) func(*testing.T, toolbox) func() {
	return func(t *testing.T, _ toolbox) func() {
		dir := t.TempDir()
		setTemplates(t, "file://"+dir+"/velocity-template-")

		// A template that names its framework by a folder beside it finds it
		// nowhere else, so name that folder.
		gomod := readAll(t, template, "go.mod")
		for line := range strings.Lines(gomod) {
			if mod, target, ok := replaceLine(line); ok && mod == framework {
				t.Setenv(frameworkEnv, filepath.Join(template, target))
			}
		}

		return func() {
			repo := filepath.Join(dir, "velocity-template-api")
			git(t, ".", "clone", "--quiet", "--bare", template, repo)
			git(t, repo, "branch", "--force", templateBranch, "HEAD")
		}
	}
}

// unsetenv takes the variable name out of the environment until the test
// ends.
func unsetenv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// farAddr returns an address of this machine that is not loopback and leads
// to addr, so it stands for another host.
func farAddr(t *testing.T, addr string) string {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(outsideIP(t), "0"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })
	go proxy(ln, addr)

	return ln.Addr().String()
}

// silentServer takes connections at addr and never answers. It makes the file
// taken at the first one. What it returns ends it and its connections.
func silentServer(t *testing.T, addr, taken string) (end func()) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}

	// Keep each connection open until the end.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			defer conn.Close()
			_ = os.WriteFile(taken, nil, 0o600)
		}
	}()

	end = sync.OnceFunc(func() {
		_ = ln.Close()
		<-done
	})
	t.Cleanup(end)

	return end
}

// killChild kills the child of the process pid that runs name.
func killChild(t *testing.T, pid int, name string) {
	t.Helper()
	out, err := exec.Command("ps", "-Ao", "pid=,ppid=,args=").Output()
	if err != nil {
		t.Fatal(err)
	}

	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[1] != strconv.Itoa(pid) || !slices.Contains(fields[2:], name) {
			continue
		}

		child, _ := strconv.Atoi(fields[0])
		if err := syscall.Kill(child, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}

		return
	}

	t.Fatalf("no child %s of %d in\n%s", name, pid, out)
}
