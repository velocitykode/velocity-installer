package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/velocitykode/prism"
)

// TestParse checks that the name and the flags come in any order.
func TestParse(t *testing.T) {
	opts, err := parse([]string{"--db", "postgres", "shop", "--react", "--no-start"})
	if err != nil {
		t.Fatal(err)
	}

	if opts.name != "shop" || opts.module != "shop" || !opts.noStart || !maps.Equal(opts.drivers, map[string]string{"db": "postgres"}) {
		t.Errorf("parse = %+v", opts)
	}

	if _, err := parse([]string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("parse(-h) = %v, want flag.ErrHelp", err)
	}

	// A flag says the project type, and --session is for pages alone.
	for args, want := range map[string][2]bool{"shop": {}, "shop --react": {true, false}, "--api shop": {true, true}, "shop --session file": {true, false}} {
		opts, err := parse(strings.Fields(args))
		if got := [2]bool{opts.typed, opts.api}; err != nil || got != want {
			t.Errorf("parse(%s) = %+v, %v; want typed, api = %v", args, opts, err, want)
		}
	}
}

// TestParseRefuses checks the command lines velocity new cannot run.
func TestParseRefuses(t *testing.T) {
	for _, args := range [][]string{
		{}, {"a", "b"}, {"Shop"}, {"net"}, {"public"}, {"../shop"}, {"shop", "--react", "--api"}, {"shop", "--api", "--session", "file"}, {"shop", "--db", "mysql"},
		{"shop", "--storage", "memory"}, {"shop", "--module", "has space"}, {"shop", "--from", "x"},
	} {
		if _, err := parse(args); !errors.Is(err, errUsage) {
			t.Errorf("parse(%q) = %v, want errUsage", args, err)
		}
	}
}

// TestExitCode checks the code of each kind of error.
func TestExitCode(t *testing.T) {
	for err, want := range map[error]int{nil: 0, errUsage: 2, errors.New("x"): 1, &prism.SignalError{Signal: syscall.SIGINT}: 130, &prism.SignalError{Signal: syscall.SIGTERM}: 143, prism.ErrCancelled: 130} {
		if got := exitCode(err); got != want {
			t.Errorf("exitCode(%v) = %d, want %d", err, got, want)
		}
	}
}

// TestRunUsage checks which commands print the usage and which fail.
func TestRunUsage(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want error
	}{{nil, errUsage}, {[]string{"make"}, errUsage}, {[]string{"-h"}, nil}, {[]string{"new", "-h"}, nil}} {
		var out bytes.Buffer
		if err := run(t.Context(), tt.args, newStdio(nil, &out, &out)); !errors.Is(err, tt.want) || !strings.Contains(out.String(), "velocity new <name>") {
			t.Errorf("run(%q) = %v, %q", tt.args, err, out.String())
		}
	}
}

// fakeTools puts a go and a bun on PATH that write their arguments to the
// log it returns and run no real tool. FAIL names the command that fails,
// such as "go build", after it printed SAY and ran HOOK; bun install always runs ALWAYS. The app the fake go builds logs and fails the same way.
func fakeTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	const script = `#!/bin/sh
echo "$(basename "$0") $*" >> "$LOG"
[ "$1" = install ] && eval "$ALWAYS"
case "$(basename "$0") $*" in "$FAIL"*) [ -n "$FAIL" ] && [ ! -e "$LOG.ok" ] && { echo "$SAY" >&2; eval "$HOOK"; exit 1; } ;; esac
[ "$(basename "$0") $1" = "go run" ] && { eval "$RUN"; exit; }
[ "$1 $2" = "pm untrusted" ] && eval "$UNTRUSTED"
case "$(basename "$0") $1" in
"go build") cp "$0" "$3" ;;
"shop ") [ -z "$FAIL" ] && sleep 30 ;;
"bun run") [ "$2" = watch ] && { eval "$WATCH"; sleep 30; } ;;
esac
exit 0
`
	for _, name := range []string{"go", "bun"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("LOG", log)
	t.Setenv("FAIL", "")
	t.Setenv("SAY", "")
	t.Setenv("HOOK", "")
	t.Setenv("ALWAYS", "")
	t.Setenv("WATCH", "")
	t.Setenv("UNTRUSTED", "")
	t.Setenv("RUN", "exit 1")
	t.Setenv("DB_URL", "")
	t.Setenv(frameworkEnv, "")
	t.Setenv("APP_ADDR", freeAddr(t.Context(), ":4500"))

	return log
}

// TestNewSteps runs velocity new without a terminal and checks it took the
// defaults and said so, that each step ran, in order, and that git init took no hook from the user's own config.
func TestNewSteps(t *testing.T) {
	tpl, log := fakeTemplate(t), fakeTools(t)
	t.Chdir(t.TempDir())

	// Give the user a git template with a hook, in each place git reads.
	hooks := filepath.Join(t.TempDir(), "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	conf := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(conf, []byte("[init]\n\ttemplateDir = "+filepath.Dir(hooks)+"\n[core]\n\thooksPath = "+hooks+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_CONFIG_GLOBAL", conf)
	t.Setenv("GIT_TEMPLATE_DIR", filepath.Dir(hooks))
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "other"))

	var out lockedBuffer
	if err := run(t.Context(), []string{"new", "shop", "--no-start", "--template", tpl}, newStdio(nil, &out, &out)); err != nil {
		t.Fatalf("run = %v\n%s", err, out.String())
	}

	if got, _ := os.ReadFile(log); string(got) != "go mod tidy\nbun install\nbun run build\ngo build -o shop .\ngo build -o shop .\nshop db migrate\n" {
		t.Errorf("steps = %q", got)
	}

	if _, err := os.Stat("shop/.git/HEAD"); err != nil {
		t.Errorf("no repo in the app: %v", err)
	}

	if _, err := os.Stat("shop/.git/hooks"); !os.IsNotExist(err) {
		t.Errorf("the app has hooks: %v", err)
	}

	if env := readAll(t, "shop", ".env"); !strings.Contains(env, "\nSTORAGE_DRIVER=local\n") || !strings.Contains(env, "\nSESSION_DRIVER=cookie\n") {
		t.Errorf(".env = %s", env)
	}

	if got := readAll(t, "shop", "drivers.go"); !strings.Contains(got, "session/cookie") || strings.Contains(got, "session/file") {
		t.Errorf("drivers.go = %s", got)
	}

	// It names the defaults it took, and ends with the address alone.
	for _, want := range []string{
		"Project type   Full stack (React), the default: no terminal to ask on. --api picks the other.\n",
		"Database       sqlite, the default: no terminal to ask on. --db picks another.\n",
		"Cache          memory, the default: no terminal to ask on. --cache picks another.\n",
		"  shop is ready. Start it with:\n    cd shop && APP_ADDR=" + os.Getenv("APP_ADDR") + " ./shop\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}

	if got := lastLine(out.String()); got != appURL(os.Getenv("APP_ADDR")) {
		t.Errorf("last line = %q", got)
	}
}

// TestNewAPI makes an API without bun on PATH and checks that it is asked the
// same, that no frontend step runs, that it links no session or rate limit
// driver, and that each hint ends at the health route.
func TestNewAPI(t *testing.T) {
	tpl, log := fakeAPITemplate(t), fakeTools(t)
	bin := filepath.Dir(log)
	if err := os.Remove(filepath.Join(bin, "bun")); err != nil {
		t.Fatal(err)
	}

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	_ = os.Symlink(gitPath, filepath.Join(bin, "git"))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	if p, err := exec.LookPath("bun"); err == nil {
		t.Skip("bun is in a system folder: ", p)
	}

	for _, fail := range []string{"", "shop db migrate"} {
		t.Chdir(t.TempDir())
		t.Setenv("FAIL", fail)
		_ = os.Remove(log)

		var out lockedBuffer
		if err := run(t.Context(), []string{"new", "shop", "--api", "--no-start", "--template", tpl}, newStdio(nil, &out, &out)); (err != nil) != (fail != "") {
			t.Fatalf("FAIL=%q: run = %v\n%s", fail, err, out.String())
		}

		if got := readAll(t, bin, "log"); got != "go mod tidy\ngo build -o shop .\ngo build -o shop .\nshop db migrate\n" {
			t.Errorf("FAIL=%q: steps = %q", fail, got)
		}

		for _, want := range []string{"Database       sqlite, the default", "Cache          memory, the default", "Making shop with db sqlite, cache memory, storage local.\n"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("FAIL=%q: no %q in\n%s", fail, want, out.String())
			}
		}

		if got := lastLine(out.String()); got != appURL(os.Getenv("APP_ADDR"))+"/health" {
			t.Errorf("FAIL=%q: last line = %q", fail, got)
		}

		for _, name := range []string{"drivers.go", ".env", ".env.example"} {
			if got := strings.ToLower(readAll(t, "shop", name)); strings.Contains(got, "session") || strings.Contains(got, "ratelimit") {
				t.Errorf("%s = %s", name, got)
			}
		}
	}
}

// TestWrongTemplate checks that --api with a template that has pages, and the
// other way round, is refused and leaves nothing.
func TestWrongTemplate(t *testing.T) {
	pages, api := fakeTemplate(t), fakeAPITemplate(t)
	fakeTools(t)
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		args []string
		want string
	}{{[]string{"--api", "--template", pages}, "leave out --api"}, {[]string{"--react", "--template", api}, "add --api"}} {
		var out lockedBuffer
		if err := run(t.Context(), append([]string{"new", "shop", "--db", "sqlite", "--cache", "memory"}, tt.args...), newStdio(nil, &out, &out)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("run(%q) = %v, want %q", tt.args, err, tt.want)
		}

		if entries, _ := os.ReadDir("."); len(entries) > 0 {
			t.Errorf("run(%q) left %v", tt.args, entries)
		}
	}
}

// lastLine returns the last line of out that is not blank.
func lastLine(out string) string {
	out = strings.TrimSpace(out)

	return strings.TrimSpace(out[strings.LastIndex(out, "\n")+1:])
}

// flags are the arguments that leave nothing to ask.
var flags = []string{"new", "shop", "--react", "--db", "postgres", "--cache", "memory"}

// TestNewStepFails checks that each step that fails is named and removes the
// app, and that a folder that was there before stays, empty.
func TestNewStepFails(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	for _, step := range []string{"go mod tidy", "bun install", "bun run build", "go build"} {
		for _, there := range []bool{false, true} {
			t.Chdir(t.TempDir())
			t.Setenv("FAIL", step)
			t.Setenv("SAY", "tool said why")
			if there {
				_ = os.Mkdir("shop", 0o755)
			}

			var out lockedBuffer
			err := run(t.Context(), append(flags, "--template", tpl), newStdio(nil, &out, &out))
			if err == nil || !strings.HasPrefix(err.Error(), step+" failed") || !strings.Contains(out.String(), "  Removed the half-made app.\n") || !strings.Contains(out.String(), "  Run it again with:\n    APP_ADDR="+os.Getenv("APP_ADDR")+" velocity new shop --react --db postgres --cache memory --template ") {
				t.Errorf("%s: run = %v\n%s", step, err, out.String())
			}

			// The step's line has the error and the end of the output, once.
			if _, ok := errors.AsType[shownError](err); !ok || strings.Count(out.String(), "exit status 1") != 1 || strings.Count(out.String(), "tool said why") != 1 {
				t.Errorf("%s: error shown = %v, output\n%s", step, ok, out.String())
			}

			entries, err := os.ReadDir("shop")
			if there != (err == nil) || len(entries) > 0 || len(halfMade(t)) > 0 {
				t.Errorf("%s: shop holds %v, %v after the failure, beside %v", step, entries, err, halfMade(t))
			}
		}
	}
}

// halfMade returns the private folders in the current folder.
func halfMade(t *testing.T) []string {
	t.Helper()
	dirs, err := filepath.Glob(".shop-new-*")
	if err != nil {
		t.Fatal(err)
	}

	return dirs
}

// TestNewKeepsOthersFiles checks that a failed run leaves what velocity did
// not make: files that appear in the private folder while it runs, a file of
// its own someone changed, and files saved to the app's own path. The same
// command then runs again when that path is free.
func TestNewKeepsOthersFiles(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	for _, there := range []bool{false, true} {
		t.Chdir(t.TempDir())
		t.Setenv("FAIL", "bun install")
		t.Setenv("HOOK", "echo a > my-notes.txt; mkdir -p mine/deep public; echo b > mine/deep/keep.txt; echo c >> main.go; echo d > public/logo.svg")
		if there {
			_ = os.Mkdir("shop", 0o755)
		}

		var out lockedBuffer
		if err := run(t.Context(), append(flags, "--template", tpl), newStdio(nil, &out, &out)); err == nil {
			t.Fatal("run passed")
		}

		dirs := halfMade(t)
		if len(dirs) != 1 {
			t.Fatalf("private folders = %v\n%s", dirs, out.String())
		}

		for _, name := range []string{"my-notes.txt", "mine/deep/keep.txt", "main.go", "public/logo.svg"} {
			if _, err := os.Stat(filepath.Join(dirs[0], name)); err != nil {
				t.Error(err)
			}
		}

		// The rest is gone, and the message lists what stayed and where.
		for _, name := range []string{"go.mod", ".env", ".git"} {
			if _, err := os.Lstat(filepath.Join(dirs[0], name)); !os.IsNotExist(err) {
				t.Errorf("%s stayed: %v", name, err)
			}
		}

		if !strings.Contains(out.String(), "/"+dirs[0]+":\n    main.go\n    mine/\n    my-notes.txt\n    public/\n") || !strings.Contains(out.String(), "Run it again with:\n") {
			t.Errorf("output = %s", out.String())
		}

		// The same command runs again.
		t.Setenv("FAIL", "")
		out = lockedBuffer{}
		if err := run(t.Context(), append(flags, "--no-start", "--template", tpl), newStdio(nil, &out, &out)); err != nil {
			t.Errorf("rerun = %v\n%s", err, out.String())
		}
	}

	// A node_modules someone made before bun install is theirs.
	t.Chdir(t.TempDir())
	m, err := makeDir("shop")
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()

	_ = os.Mkdir(filepath.Join(m.dir, "node_modules"), 0o755)
	m.claim([]string{"node_modules", "bun.lock"})
	_ = os.WriteFile(filepath.Join(m.dir, "bun.lock"), nil, 0o644)
	if left, err := m.remove(); err != nil || !slices.Equal(left, []string{"node_modules/"}) {
		t.Errorf("remove left %q, %v", left, err)
	}
}

// TestNewPathTaken checks that files saved to the app's path while the steps
// run stop the app from taking it, and stay.
func TestNewPathTaken(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	for put, stays := range map[string]string{
		"mkdir ../shop; echo a > ../shop/my-notes.txt": "shop/my-notes.txt",
		"echo a > ../shop": "shop",
		"mkdir ../precious; echo a > ../precious/gold.txt; ln -s precious ../shop": "shop/gold.txt",
		"mkdir ../precious; ln -s precious ../shop":                                "shop/../precious",
	} {
		t.Chdir(t.TempDir())
		t.Setenv("ALWAYS", put)

		var out lockedBuffer
		err := run(t.Context(), append(flags, "--no-start", "--template", tpl), newStdio(nil, &out, &out))
		if err == nil || !strings.Contains(err.Error(), "was taken while velocity ran") || !strings.Contains(out.String(), "Pick another name") || len(halfMade(t)) > 0 {
			t.Errorf("%s: run = %v, beside %v\n%s", put, err, halfMade(t), out.String())
		}

		// Whatever took the path is as it was put there.
		if _, err := os.Stat(stays); err != nil {
			t.Errorf("%s: %v", put, err)
		}
	}
}

// TestNewFolderReplaced checks that a failed run deletes nothing when the
// private folder was moved and a link or another folder took its place.
func TestNewFolderReplaced(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	for _, put := range []string{`ln -s ../precious "$d"`, `mv ../precious "$d"`, ":"} {
		dir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(dir, "precious"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "precious", "gold.txt"), []byte("gold"), 0o644)
		_ = os.Mkdir(filepath.Join(dir, "work"), 0o755)
		t.Chdir(filepath.Join(dir, "work"))
		t.Setenv("FAIL", "bun install")
		t.Setenv("HOOK", `d=$(basename "$PWD"); cd ..; mv "$d" moved; `+put)

		var out lockedBuffer
		if err := run(t.Context(), append(flags, "--template", tpl), newStdio(nil, &out, &out)); err == nil || !strings.Contains(out.String(), "moved or replaced while velocity ran") {
			t.Errorf("%s: run = %v\n%s", put, err, out.String())
		}

		gold := "../precious/gold.txt"
		if strings.HasPrefix(put, "mv") {
			gold = filepath.Join(halfMade(t)[0], "gold.txt")
		}

		for _, name := range []string{gold, "moved/main.go"} {
			if _, err := os.Stat(name); err != nil {
				t.Errorf("%s: %v", put, err)
			}
		}
	}
}

// TestNewMigrateFails checks that a failed db migrate keeps the app, does
// not start it, says what to run and is an error, which a CI job sees.
func TestNewMigrateFails(t *testing.T) {
	tpl, log := fakeTemplate(t), fakeTools(t)
	t.Setenv("FAIL", "shop db migrate")
	for say, want := range map[string]string{
		"dial tcp 127.0.0.1:5432: connect: connection refused":             "Nothing answers at the database address.",
		`error="FATAL: database \"shop\" does not exist (SQLSTATE 3D000)"`: "    createdb -h 127.0.0.1 -p 5432 shop\n",
		"something else": "Fix the cause above. Make the database shop, if it is not there yet:\n",
	} {
		t.Chdir(t.TempDir())
		t.Setenv("SAY", say)
		_ = os.Remove(log)

		var out lockedBuffer
		if err := run(t.Context(), append(flags, "--template", tpl), newStdio(nil, &out, &out)); exitCode(err) != 1 {
			t.Errorf("%s: run = %v, want exit 1", say, err)
		}

		if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "  cd shop && ./shop db migrate\n") || !strings.Contains(out.String(), "set up but not started") {
			t.Errorf("%s: output = %s", say, out.String())
		}

		if strings.Count(out.String(), "exit status 1") != 1 || lastLine(out.String()) != appURL(os.Getenv("APP_ADDR")) {
			t.Errorf("%s: the error is not there once, or the address not last:\n%s", say, out.String())
		}

		if got, _ := os.ReadFile(log); strings.Contains(string(got), "shop \n") || strings.Contains(string(got), "bun run watch") || strings.Count(string(got), "shop db migrate\n") != 1 {
			t.Errorf("%s: ran on after the failure: %q", say, got)
		}

		if _, err := os.Stat("shop/main.go"); err != nil {
			t.Errorf("%s: the app is gone: %v", say, err)
		}
	}
}

// TestNewStarts checks that the server and the frontend watch start, that a
// signal stops both and keeps the app, and that a server that fails stops
// the watch and says how to start again.
func TestNewStarts(t *testing.T) {
	tpl, log := fakeTemplate(t), fakeTools(t)
	t.Chdir(t.TempDir())

	// Give the watch a child that ignores the signal.
	group := filepath.Join(t.TempDir(), "group")
	t.Setenv("WATCH", "(trap '' INT TERM; sleep 60) & echo $$ > '"+group+"'")

	// Send the signal once both run.
	ctx, cancel := context.WithCancelCause(t.Context())
	go func() {
		for ctx.Err() == nil {
			if got, _ := os.ReadFile(log); strings.Contains(string(got), "shop \n") && strings.Contains(string(got), "bun run watch\n") && groupOf(group) > 0 {
				cancel(&prism.SignalError{Signal: syscall.SIGINT})
			}

			time.Sleep(10 * time.Millisecond)
		}
	}()

	var out lockedBuffer
	begin := time.Now()
	err := run(ctx, append(flags, "--template", tpl), newStdio(nil, &out, &out))
	if exitCode(err) != 130 || time.Since(begin) > 20*time.Second {
		t.Errorf("run = %v after %v\n%s", err, time.Since(begin), out.String())
	}

	if _, err := os.Stat("shop/main.go"); err != nil {
		t.Errorf("the app is gone: %v", err)
	}

	if !groupGone(groupOf(group)) {
		t.Error("a child of the watch runs on")
	}

	// Make the server fail, as one whose port is taken does.
	t.Chdir(t.TempDir())
	t.Setenv("FAIL", "shop ")
	t.Setenv("SAY", "")
	out = lockedBuffer{}
	opts := options{name: "shop"}
	if err := os.WriteFile("shop", []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	err = start(t.Context(), ".", opts, newStdio(nil, &out, &out))
	if err == nil || !strings.Contains(err.Error(), "./shop: exit status 1") || strings.Count(out.String(), "exit status 1") != 1 || !strings.Contains(out.String(), "set up but stopped. Start it with:") {
		t.Errorf("start = %v\n%s", err, out.String())
	}
}

// TestNewRefuses checks what is refused before a question is asked.
func TestNewRefuses(t *testing.T) {
	tpl, api := fakeTemplate(t), fakeAPITemplate(t)
	fakeTools(t)
	t.Chdir(t.TempDir())
	_ = os.Mkdir("taken", 0o755)
	_ = os.WriteFile("taken/x", nil, 0o644)

	refused := func(name, want string) {
		t.Helper()
		var out lockedBuffer
		err := run(t.Context(), []string{"new", name, "--react", "--template", tpl}, newStdio(nil, &out, &out))
		if err == nil || !strings.Contains(err.Error(), want) || out.String() != "" {
			t.Errorf("run(new %s) = %v, %q; want %q and no question", name, err, out.String(), want)
		}
	}

	refused("taken", "not empty")
	_ = os.Symlink("empty", "linked")
	refused("linked", "a file or a link")
	t.Setenv(frameworkEnv, t.TempDir())
	refused("shop", frameworkEnv)

	// Without bun on PATH.
	bin := t.TempDir()
	for _, tool := range []string{"git", "go"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}

		_ = os.Symlink(p, filepath.Join(bin, tool))
	}

	t.Setenv("PATH", bin)
	t.Setenv(frameworkEnv, "")
	refused("shop", "bun is not on PATH")

	// The wrong template comes before bun, which an API does not need.
	pages := tpl
	tpl = api
	refused("shop", "add --api")

	// When React is only the answer to the question, it says what needs none.
	tpl = pages
	var out lockedBuffer
	if err := run(t.Context(), []string{"new", "shop", "--template", tpl}, newStdio(nil, &out, &out)); err == nil || !strings.Contains(err.Error(), "--api, needs no bun") || strings.Contains(out.String(), "Database") {
		t.Errorf("run without bun = %v\n%s", err, out.String())
	}
}

// TestStartTaken checks that an address another program answers on starts
// nothing, and that the last line is a free one with the command for it.
func TestStartTaken(t *testing.T) {
	log := fakeTools(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	t.Setenv("APP_ADDR", ln.Addr().String())

	var out lockedBuffer
	err = start(t.Context(), t.TempDir(), options{name: "shop"}, newStdio(nil, &out, &out))
	if exitCode(err) != 1 || !strings.Contains(out.String(), "another program answers on http://"+ln.Addr().String()+", so shop was not started") {
		t.Errorf("start = %v\n%s", err, out.String())
	}

	free := strings.TrimPrefix(lastLine(out.String()), "http://")
	if free == ln.Addr().String() || !strings.Contains(out.String(), "cd shop && APP_ADDR="+free+" ./shop\n") || taken(t.Context(), free) {
		t.Errorf("points at %q:\n%s", free, out.String())
	}

	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Error("it started something")
	}
}

// TestTakenHints checks that an app that is not started, by --no-start or by
// a failed migrate, is not pointed at an address another program answers on.
func TestTakenHints(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	t.Setenv("APP_ADDR", ln.Addr().String())
	for _, fail := range []string{"", "shop db migrate"} {
		t.Chdir(t.TempDir())
		t.Setenv("FAIL", fail)

		var out lockedBuffer
		if err := run(t.Context(), append(flags, "--no-start", "--template", tpl), newStdio(nil, &out, &out)); (err != nil) != (fail != "") {
			t.Errorf("FAIL=%q: run = %v", fail, err)
		}

		free := strings.TrimPrefix(lastLine(out.String()), "http://")
		if free == ln.Addr().String() || !strings.Contains(out.String(), " APP_ADDR="+free+" ./shop\n") {
			t.Errorf("FAIL=%q: points at %q:\n%s", fail, free, out.String())
		}
	}
}

// TestFreeAddr checks that a taken last port leads to a port that is free.
func TestFreeAddr(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:65535")
	if err != nil {
		t.Skip("port 65535 is not to be had: ", err)
	}
	defer ln.Close()

	other, err := net.Listen("tcp", "127.0.0.1:4000")
	if err == nil {
		defer other.Close()
	}

	if got := freeAddr(t.Context(), "127.0.0.1:65535"); taken(t.Context(), got) {
		t.Errorf("freeAddr = %s, which is taken", got)
	}
}

// TestWarnings checks which lines of a step that worked are shown.
func TestWarnings(t *testing.T) {
	for out, want := range map[string]string{
		"go: downloading x v1\n":                                                 "",
		"built warning.tsx 1 KB\nwarnings.js\n":                                  "",
		"ok\nwarn: old peer\n   at package.json:3\n\n  12 KB\ndone\n":            "warn: old peer\n   at package.json:3",
		"\x1b[33mwarn\x1b[0m: colored\r\n":                                       "warn: colored",
		"ld: warning: too new\nBlocked 1 postinstall. Run `bun pm untrusted`.\n": "ld: warning: too new\nBlocked 1 postinstall. Run `bun pm untrusted`.",
		"time=x level=WARN msg=\"slow\"\nlevel=INFO msg=up\n":                    "time=x level=WARN msg=\"slow\"",
		"10%\r50%\rwarn: slow\r\n  a mirror\r\n100%\r\n":                         "… warn: slow\n  a mirror",
		"warn: gone\r100%\n":                                                     "warn: gone",
		"warn: a\n  10%\r  at x.js\nok\n":                                        "warn: a\n  … at x.js",
	} {
		if got := warnings(out); got != want {
			t.Errorf("warnings(%q) = %q, want %q", out, got, want)
		}
	}

	// A step shows them under its own line.
	var out lockedBuffer
	s := step{title: "bun install", argv: []string{"sh", "-c", "echo fine; echo 'warn: old peer' >&2"}}
	if _, err := runStep(t.Context(), t.TempDir(), s, newStdio(nil, &out, &out)); err != nil || !strings.Contains(out.String(), "! bun install    warn: old peer\n") || strings.Contains(out.String(), "fine") {
		t.Errorf("runStep = %v\n%s", err, out.String())
	}
}

// TestBlockedScripts checks that bun's line about blocked install scripts is
// hidden for the template's two packages alone.
func TestBlockedScripts(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	const parcel, oxide = "./node_modules/@parcel/watcher @2.6.0", "./node_modules/@tailwindcss/oxide @4.1.11"
	for _, tt := range []struct {
		name, says, untrusted string
		hidden                bool
	}{
		{"both known", "Blocked 2 postinstalls.", "echo '" + parcel + "'; echo ' » [install]: node x.js'; echo '" + oxide + "'", true},
		{"one known", "Blocked 1 postinstall.", "echo '" + oxide + "'", true},
		{"drawn again", "1 package\\rBlocked 1 postinstall.", "echo '" + oxide + "'", true},
		{"one more", "Blocked 3 postinstalls.", "echo '" + parcel + "'; echo '" + oxide + "'; echo './node_modules/evil @1.0.0'", false},
		{"another one", "Blocked 1 postinstall.", "echo './node_modules/evil @1.0.0'", false},
		{"a known name inside another", "Blocked 1 postinstall.", "echo './node_modules/evil/node_modules/@parcel/watcher @1.0.0'", false},
		{"one not named", "Blocked 3 postinstalls.", "echo '" + parcel + "'; echo '" + oxide + "'", false},
		{"bun does not say", "Blocked 2 postinstalls.", "exit 1", false},
	} {
		t.Chdir(t.TempDir())
		t.Setenv("ALWAYS", "echo 'warn: old peer'; echo '"+tt.says+" Run bun pm untrusted for details.'")
		t.Setenv("UNTRUSTED", tt.untrusted)

		var out lockedBuffer
		if err := run(t.Context(), append(flags, "--no-start", "--template", tpl), newStdio(nil, &out, &out)); err != nil {
			t.Errorf("%s: run = %v", tt.name, err)
		}

		if strings.Contains(out.String(), "Blocked") == tt.hidden || !strings.Contains(out.String(), "warn: old peer\n") {
			t.Errorf("%s: want hidden = %v in\n%s", tt.name, tt.hidden, out.String())
		}
	}
}

// TestVerbose checks that --verbose shows every line of a tool once, and
// that a failed run without it names it.
func TestVerbose(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	t.Setenv("ALWAYS", "seq -f 'line %g.' 30; echo 'warn: old peer' >&2; printf 'no end'")
	for _, fail := range []string{"", "bun install"} {
		for _, verbose := range []bool{false, true} {
			t.Chdir(t.TempDir())
			t.Setenv("FAIL", fail)
			args := append(flags, "--no-start", "--template", tpl)
			if verbose {
				args = append(args, "--verbose")
			}

			var out lockedBuffer
			if err := run(t.Context(), args, newStdio(nil, &out, &out)); (err != nil) != (fail != "") {
				t.Errorf("run = %v", err)
			}

			// The first line is far above the end that a failed step shows.
			got := out.String()
			for _, line := range []string{"  line 1.\n", "  line 30.\n", "warn: old peer\n", "no end\n"} {
				want := 0
				if verbose || fail != "" && line != "  line 1.\n" || strings.HasPrefix(line, "warn") {
					want = 1
				}

				if n := strings.Count(got, line); n != want {
					t.Errorf("FAIL=%q verbose=%v: %q shown %d times, want %d:\n%s", fail, verbose, line, n, want, got)
				}
			}

			if hint := strings.Contains(got, "Add --verbose"); hint != (fail != "" && !verbose) {
				t.Errorf("FAIL=%q verbose=%v: hint = %v", fail, verbose, hint)
			}
		}
	}
}

// TestRedrawn checks that a line a tool drew again shows its last state, a
// mark for what is left out, and each warning that was drawn over.
func TestRedrawn(t *testing.T) {
	for line, want := range map[string][]string{
		"":                               {""},
		"  plain":                        {"  plain"},
		"windows\r":                      {"windows"},
		"\rfirst":                        {"first"},
		"10%\r50%\r100%":                 {"… 100%"},
		"100%\r100%":                     {"100%"},
		"  10%\r  100%\r":                {"  … 100%"},
		"10%\r\x1b[K100%\r\x1b[2K":       {"… 100%"},
		"10%\r\x1b[32mdone\x1b[0m":       {"… \x1b[32mdone\x1b[0m"},
		"10%\rwarn: old\r90%\r100%":      {"… warn: old", "… 100%"},
		"\x1b[33mwarn\x1b[0m: old\rdone": {"\x1b[33mwarn\x1b[0m: old", "… done"},
		"warn: a\rwarn: a\rwarn: b\rok":  {"warn: a", "… warn: b", "… ok"},
		"deprecated 1/9\rdeprecated 2/9\rdeprecated 9/9\rok": {"… deprecated 9/9", "… ok"},
		"deprecated 1/9\r10%\rdeprecated 9/9":                {"… deprecated 9/9"},
	} {
		if got := redrawn(line); !slices.Equal(got, want) {
			t.Errorf("redrawn(%q) = %q, want %q", line, got, want)
		}
	}
}

// TestLineWriter checks that each line comes out once and without its end,
// however the tool's writes cut it.
func TestLineWriter(t *testing.T) {
	const text = "one\r\n\n10%\r50%\r100%\n\rtwo\nend\rend 2"
	want := []string{"one", "", "… 100%", "two", "… end 2"}
	for size := 1; size <= len(text); size++ {
		var got []string
		w := &lineWriter{print: func(line string) { got = append(got, line) }}
		for part := range slices.Chunk([]byte(text), size) {
			_, _ = w.Write(part)
		}

		w.flush()
		if !slices.Equal(got, want) {
			t.Errorf("%d bytes at a time: %q, want %q", size, got, want)
		}
	}
}

// TestAgain checks that a shell reads the rerun command back as it was.
func TestAgain(t *testing.T) {
	args := []string{"shop", "--template", "/my code/it's", "--module", "example.com/a", "$(x)", ""}
	got, err := exec.Command("sh", "-c", `velocity() { printf '%s\n' "$@"; }; `+again(args)).Output()
	if want := "new\n" + strings.Join(args, "\n") + "\n"; err != nil || string(got) != want {
		t.Errorf("shell read %q, %v; want %q", got, err, want)
	}
}
