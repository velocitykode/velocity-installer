package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/velocitykode/prism"
)

// stopped reports whether a signal, or Ctrl+C at a question, ended the
// command.
func stopped(err error) bool {
	_, signaled := errors.AsType[*prism.SignalError](err)

	return signaled || errors.Is(err, prism.ErrCancelled)
}

// exitCode returns the exit code for err: 0 for nil, 2 for bad usage, 128
// plus the signal for one that stopped the command, 130 for Ctrl+C at a
// question, else 1.
func exitCode(err error) int {
	se, signaled := errors.AsType[*prism.SignalError](err)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		return 2
	case signaled:
		sig, _ := se.Signal.(syscall.Signal)
		return 128 + int(sig)
	case errors.Is(err, prism.ErrCancelled):
		return 128 + int(syscall.SIGINT)
	}

	return 1
}

// watchSignals returns ctx, canceled with a *prism.SignalError when SIGINT,
// SIGTERM, SIGHUP or SIGPIPE arrives, and a stop that ends the watch. Prism watches
// too while a step runs, and either may be first. SIGPIPE means that
// what read velocity's output is gone. A SIGHUP or SIGPIPE velocity was
// started to ignore, as under nohup, stays ignored.
func watchSignals(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	for _, s := range []os.Signal{syscall.SIGHUP, syscall.SIGPIPE} {
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}

	// Wait for a signal until stop.
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case s := <-sigs:
			cancel(&prism.SignalError{Signal: s})
		case <-ctx.Done():
		}
	})

	return ctx, func() {
		signal.Stop(sigs)
		cancel(nil)
		wg.Wait()
	}
}

// command returns argv to run in dir in a process group of its own. When
// ctx ends the whole group gets the signal that stopped velocity, else
// SIGTERM, then the command is killed after 10 seconds.
func command(ctx context.Context, dir string, stdout, stderr io.Writer, argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		sig := syscall.SIGTERM
		if se, ok := errors.AsType[*prism.SignalError](context.Cause(ctx)); ok {
			sig, _ = se.Signal.(syscall.Signal)
		}

		// The tool's own output is not gone.
		if sig == syscall.SIGPIPE {
			sig = syscall.SIGTERM
		}

		return syscall.Kill(-cmd.Process.Pid, sig)
	}
	cmd.WaitDelay = 10 * time.Second

	return cmd
}

// runGroup runs cmd. When ctx ended it, nothing it started is left.
func runGroup(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Run()
	if ctx.Err() != nil {
		killGroup(cmd)
	}

	return err
}

// killGroup ends what a command that was stopped left in its process group:
// a child may ignore the signal that ended the command.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// step is one command velocity new runs.
type step struct {
	// title is its name on the screen.
	title string
	// argv is the program and its arguments.
	argv []string
	// env is its environment; nil is velocity's own.
	env []string
	// makes are the paths it makes or rewrites.
	makes []string
	// means says what it means when it fails.
	means string
	// quiet, when set, takes the warnings the user need not see out of those
	// the step gave in dir.
	quiet func(ctx context.Context, dir, warnings string) string
	// repair, when set, may mend what made the step fail in dir, from its
	// output, and reports whether to run the step again.
	repair func(ctx context.Context, dir, out string, std stdio) bool
}

// steps returns what velocity new runs in the private folder, in order. git
// init reads no system, global or template config, so none of them can add a
// hook to the app.
func steps(opts options) []step {
	const download = " It downloads what is not on this computer yet, so check the network first."

	// Say who can mend a template that does not build.
	mend := "Fix it in " + opts.template + " and commit it there."
	if opts.template == "" {
		mend = "That is not your doing: please report it at " + templateURL(opts.api) + "/issues."
	}

	list := []step{
		{
			title: "git init",
			argv:  []string{"git", "-c", "core.hooksPath=/dev/null", "init", "--quiet", "--template=", "--initial-branch=main"},
			env:   gitEnv(),
			makes: []string{".git"},
			means: "git could not make the app's repository.",
		},
		{
			title: "go mod tidy",
			argv:  []string{"go", "mod", "tidy"},
			makes: []string{"go.mod", "go.sum"},
			means: "Go could not get the app's modules." + download,
		},
		{
			title: "bun install",
			argv:  []string{"bun", "install"},
			makes: []string{"bun.lock", "node_modules"},
			quiet: hideBlocked,
			means: "bun could not get the frontend's packages." + download,
		},
		{
			title: "bun run build",
			argv:  []string{"bun", "run", "build"},
			makes: []string{"public/build", "resources/css/.gen"},
			means: "The template's frontend does not build. " + mend,
		},
		{
			title: "go build",
			argv:  []string{"go", "build", "-o", opts.name, "."},
			makes: []string{opts.name},
			means: "The app does not compile: the template and the framework do not fit together. " + mend,
		},
	}

	// An API has no frontend.
	return slices.DeleteFunc(list, func(s step) bool { return opts.api && s.argv[0] == "bun" })
}

// lastSteps returns what velocity new runs once the app is in its folder.
// The first builds the binary again, so its debug paths name that folder.
// db keeps what became of a database that was missing.
func lastSteps(opts options, db *created) []step {
	create := func(ctx context.Context, dir, out string, std stdio) bool {
		if !strings.Contains(out, missingState) {
			return false
		}

		*db = createDatabase(ctx, dir)
		if db.State == "made" {
			std.ui.Success("database", "made "+db.Name)
		}

		return db.State == "made" || db.State == "there"
	}

	return []step{
		{title: "final build", argv: []string{"go", "build", "-o", opts.name, "."}},
		{title: "db migrate", argv: []string{"./" + opts.name, "db", "migrate"}, repair: create},
	}
}

// setup runs each step in the private folder and stops at the first that
// fails. It returns what that means, or "" when a signal stopped it.
func setup(ctx context.Context, app App, opts options, std stdio) (string, error) {
	for _, s := range steps(opts) {
		app.made.claim(s.makes)
		_, err := runStep(ctx, app.made.dir, s, std)
		switch {
		case stopped(err):
			return "", err
		case err != nil:
			return s.means, err
		}
	}

	return "", nil
}

// finish runs each last step in the app's folder. The app is whole by then,
// so a step that fails or is stopped keeps it, and finish says what to run.
func finish(ctx context.Context, app App, opts options, std stdio) error {
	var db created
	last := lastSteps(opts, &db)
	for i, s := range last {
		out, err := runStep(ctx, app.Dir, s, std)
		if err == nil {
			continue
		}

		// Name the commands that are left.
		err = std.show(err)
		todo := []string{"cd " + opts.name}
		for _, s := range last[i:] {
			todo = append(todo, strings.Join(s.argv, " "))
		}

		std.ui.Print("\n" + fix(stopped(err), out, opts, db, strings.Join(todo, " && ")))
		std.ui.Print("\n" + opts.name + " is set up but not started. After that, " + lowerFirst(startHint(context.WithoutCancel(ctx), opts, "")))

		return err
	}

	return nil
}

// runStep runs s in dir as one line on the screen and returns its output,
// whose warnings the user sees too, or all of it when std is verbose.
func runStep(ctx context.Context, dir string, s step, std stdio) (string, error) {
	var out, warned string
	shown := false
	err := std.ui.Run(ctx, s.title, func(ctx context.Context, step *prism.Step) error {
		var err error
		out, err = runTool(ctx, dir, s, std)

		// Run it once more when what it lacked is there now.
		if err != nil && ctx.Err() == nil && s.repair != nil && s.repair(ctx, dir, out, std) {
			out, err = runTool(ctx, dir, s, std)
		}

		// Prism shows the end of the output of a step that fails; a verbose
		// run has shown it by then.
		if !std.verbose {
			_, _ = io.WriteString(step, out)
		}

		// The step's line shows an error from here on. A signal from before
		// or after has no line.
		shown = err != nil || ctx.Err() != nil
		if shown || std.verbose {
			return err
		}

		// Pick the warnings.
		warned = warnings(out)
		if warned != "" && s.quiet != nil {
			warned = s.quiet(ctx, dir, warned)
			shown = ctx.Err() != nil
		}

		return nil
	})

	switch {
	case err == nil:
		if warned != "" {
			std.ui.Warning(s.title, warned)
		}

		return out, nil
	case !stopped(err):
		err = fmt.Errorf("%s failed: %w", s.title, err)
	}

	if shown {
		err = shownError{err}
	}

	return out, err
}

// runTool runs s's command in dir and returns its output, which the user
// sees at once when std is verbose.
func runTool(ctx context.Context, dir string, s step, std stdio) (string, error) {
	var out lockedBuffer
	var w io.Writer = &out
	if std.verbose {
		all := &lineWriter{print: func(line string) { std.ui.Muted(line) }}
		defer all.flush()

		w = io.MultiWriter(all, &out)
	}

	cmd := command(ctx, dir, w, w, s.argv...)
	cmd.Env = s.env
	err := runGroup(ctx, cmd)

	return out.String(), err
}

// warning finds a line of a tool's output the user should see although the
// step worked.
var warning = regexp.MustCompile(`(?i)(^|[\s:=("\[])(warn|warnings?|blocked|deprecated)([\s:,;)"\]]|\.?$)`)

// colors finds the codes that colour a tool's output.
var colors = regexp.MustCompile("\x1b\\[[0-9;]*m")

// erases finds the codes that clear a line before a tool draws it again.
var erases = regexp.MustCompile("\x1b\\[[0-2]?K")

// digits finds the numbers in a line, such as a counter.
var digits = regexp.MustCompile(`[0-9]+`)

// redrawn returns what to show of a line that a tool may have drawn again
// after \r: its last state, and before it each warning that was drawn over.
// Of states that differ only in their numbers it takes the last. A … stands
// for text that is left out.
func redrawn(line string) []string {
	// Take the states with text in them, each once in a row.
	var states []string
	for s := range strings.SplitSeq(line, "\r") {
		if strings.Contains(line, "\r") {
			s = erases.ReplaceAllString(s, "")
		}

		blank := strings.TrimSpace(colors.ReplaceAllString(s, "")) == ""
		if !blank && (len(states) == 0 || states[len(states)-1] != s) {
			states = append(states, s)
		}
	}

	if len(states) == 0 {
		return []string{""}
	}

	// Find the last of those that differ only in their numbers.
	shape := func(s string) string { return digits.ReplaceAllString(colors.ReplaceAllString(s, ""), "0") }
	newest := map[string]int{}
	for i, s := range states {
		newest[shape(s)] = i
	}

	// Keep the warnings and the last state.
	var show []string
	for i, s := range states {
		key := shape(s)
		if i < len(states)-1 && (newest[key] != i || !warning.MatchString(key)) {
			continue
		}

		if i > 0 {
			text := strings.TrimLeft(s, " \t")
			s = s[:len(s)-len(text)] + "… " + text
		}

		show = append(show, s)
	}

	return show
}

// warnings returns the warnings in out, each with the indented lines that
// follow it.
func warnings(out string) string {
	var found []string
	in := false
	for whole := range strings.Lines(colors.ReplaceAllString(out, "")) {
		for _, line := range redrawn(strings.TrimRight(whole, "\r\n")) {
			more := in && strings.TrimSpace(line) != "" && strings.TrimLeft(line, " \t") != line
			in = more || warning.MatchString(line)
			if in {
				found = append(found, line)
			}
		}
	}

	return strings.Join(found, "\n")
}

// knownBlocked are the packages of the template whose install scripts bun
// blocks, as it does for every package nobody trusted. They stay blocked:
// nothing needs them, and scripts of others should not run by themselves.
var knownBlocked = []string{
	// Its install script compiles the package with node-gyp, when
	// npm_config_build_from_source=true asks for that. Else it does nothing.
	"@parcel/watcher",
	// Its postinstall script downloads the binary for this platform from
	// registry.npmjs.org when it is missing. bun install has installed it, as
	// a package of its own.
	"@tailwindcss/oxide",
}

// blockedLine is what bun install says about scripts it blocked: how many,
// but not whose.
var blockedLine = regexp.MustCompile(`(?m)^(?:… )?Blocked (\d+) postinstalls?\..*\n?`)

// blockedPackage finds the folder of each in what bun pm untrusted prints.
var blockedPackage = regexp.MustCompile(`(?m)^\./node_modules/(\S+) @`)

// hideBlocked takes the line about blocked scripts out of warnings when bun
// names the packages in dir and each is a known one.
func hideBlocked(ctx context.Context, dir, warnings string) string {
	line := blockedLine.FindStringSubmatch(warnings)
	if line == nil {
		return warnings
	}

	// Ask bun whose scripts they are.
	var out lockedBuffer
	if err := runGroup(ctx, command(ctx, dir, &out, io.Discard, "bun", "pm", "untrusted")); err != nil {
		return warnings
	}

	// Keep the line for a package that is not known, or that bun left out.
	found := blockedPackage.FindAllStringSubmatch(colors.ReplaceAllString(out.String(), ""), -1)
	if strconv.Itoa(len(found)) != line[1] {
		return warnings
	}

	for _, m := range found {
		if !slices.Contains(knownBlocked, m[1]) {
			return warnings
		}
	}

	return strings.TrimSpace(strings.Replace(warnings, line[0], "", 1))
}

// lineWriter passes each whole line written to it to print, as redrawn shows
// it. A command's stdout and stderr are one writer, so no two writes overlap.
type lineWriter struct {
	print func(line string)
	part  []byte
}

// Write prints the lines p ends.
func (w *lineWriter) Write(p []byte) (int, error) {
	w.part = append(w.part, p...)
	for {
		line, rest, ok := bytes.Cut(w.part, []byte("\n"))
		if !ok {
			return len(p), nil
		}

		w.show(line)
		w.part = rest
	}
}

// flush prints a last line that has no end.
func (w *lineWriter) flush() {
	if len(w.part) > 0 {
		w.show(w.part)
		w.part = nil
	}
}

// show prints line.
func (w *lineWriter) show(line []byte) {
	for _, s := range redrawn(string(line)) {
		w.print(s)
	}
}

// lockedBuffer is a buffer that a command's stdout and stderr can write
// at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

// String returns what was written.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// missingDB finds the database Postgres says is not there; the log may
// escape the quotes.
var missingDB = regexp.MustCompile(`database \\*"([^"\\]+)\\*" does not exist`)

// fix returns how to go on after a last step failed or was stopped, from
// what its output says went wrong and what became of a missing database db;
// todo is the commands that are left.
func fix(stopped bool, out string, opts options, db created, todo string) string {
	if text := db.advice(todo); text != "" {
		return text
	}

	// Say what is wrong.
	var text []string
	missing := missingDB.FindStringSubmatch(out)
	switch {
	case stopped:
	case missing != nil:
		text = append(text, "The database "+missing[1]+" does not exist.")
	case strings.Contains(out, "connection refused"):
		// A DB_URL of the run's own wins over .env.
		where := "DB_URL"
		if os.Getenv("DB_URL") == "" {
			where += " in " + opts.name + "/.env"
		}

		text = append(text, "Nothing answers at the database address. Start the server, or point "+where+" at a running one.")
	default:
		text = append(text, "Fix the cause above.")
	}

	// db migrate makes no database, so name it while it may be missing. Without
	// its server a createdb could make it on another one, so none is printed.
	first := createFirst(opts)
	if missing != nil && !stopped && !strings.Contains(first, "\n") {
		first = "Make it on the server DB_URL names."
	}

	if first != "" && db.State == "" {
		text = append(text, first)
	}

	finish := "Finish the setup with:\n  " + todo
	if len(text) == 0 {
		return finish
	}

	return strings.Join(text, " ") + "\n\nThen " + lowerFirst(finish)
}

// given returns the variables of names that are set, as a shell takes them
// before a command. A command velocity prints needs those its own run had.
func given(names ...string) string {
	var out strings.Builder
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			out.WriteString(n + "=" + quoteShell(v) + " ")
		}
	}

	return out.String()
}

// again returns the command line that runs velocity new with args.
func again(args []string) string {
	words := []string{given("APP_ADDR", frameworkEnv) + "velocity", "new"}
	for _, a := range args {
		words = append(words, quoteShell(a))
	}

	return strings.Join(words, " ")
}

// plainWord is an argument a shell reads as it is.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// quoteShell returns arg as a shell reads it back.
func quoteShell(arg string) string {
	if plainWord.MatchString(arg) {
		return arg
	}

	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// startHint is how to start the app by hand, and on its last line where it
// answers: an address nothing else answers on. It names one that is taken.
// The command starts with cd, which is empty when the shell is in the app's
// folder by then.
func startHint(ctx context.Context, opts options, cd string) string {
	run, addr := given("APP_ADDR")+"./"+opts.name, appAddr()
	text := "Start it with:"
	if taken(ctx, addr) {
		free := freeAddr(ctx, addr)
		text = "Start it on port " + port(free) + ", as " + port(addr) + " is taken:"
		addr = free
		run = "APP_ADDR=" + quoteShell(addr) + " ./" + opts.name
	}

	// DB_URL may hold a password, so name it and do not print it.
	if os.Getenv("DB_URL") != "" {
		text = "Keep DB_URL set as it is now. " + text
	}

	return text + "\n  " + cd + run + "\n\nThen open:\n" + pageURL(addr, opts)
}

// lowerFirst returns s with its first letter, an ASCII one, in lower case.
func lowerFirst(s string) string { return strings.ToLower(s[:1]) + s[1:] }

// start runs the app's server and, with pages, the frontend watch until a
// signal or one of them ends. It stops both and returns the first error, or the signal.
func start(ctx context.Context, dir string, opts options, std stdio) error {
	// Leave an address something else answers on alone.
	addr := appAddr()
	if taken(ctx, addr) {
		err := std.show(fmt.Errorf("another program answers on %s, so %s was not started", appURL(addr), opts.name))
		std.ui.Print("\n" + startHint(ctx, opts, "cd "+opts.name+" && "))

		return err
	}

	// Start each; when one ends, stop the other. What they print goes to the
	// terminal as it is.
	run, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	std.ui.Print("\nStarting " + opts.name + ". Press Ctrl+C to stop.\n\n" + pageURL(addr, opts))
	std.ui.Newline()
	procs := [][]string{{"./" + opts.name}}
	if !opts.api {
		procs = append(procs, []string{"bun", "run", "watch"})
	}

	var wg sync.WaitGroup
	for _, argv := range procs {
		cmd := command(run, dir, std.out, std.err, argv...)
		if err := cmd.Start(); err != nil {
			cancel(fmt.Errorf("%s: %w", strings.Join(argv, " "), err))
			break
		}

		wg.Go(func() {
			err := cmd.Wait()
			if err == nil {
				err = errors.New("ended")
			}

			cancel(fmt.Errorf("%s: %w", strings.Join(argv, " "), err))
			killGroup(cmd)
		})
	}

	wg.Wait()

	// A signal ends the run with its own code.
	err := context.Cause(run)
	if stopped(err) {
		return err
	}

	err = std.show(err)
	std.ui.Print("\n" + opts.name + " is set up but stopped. " + startHint(ctx, opts, "cd "+opts.name+" && "))

	return err
}

// appAddr returns the address the app listens on: APP_ADDR's, else the
// template's default.
func appAddr() string { return cmp.Or(os.Getenv("APP_ADDR"), ":4000") }

// appURL returns where a browser finds an app that listens on addr.
func appURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}

	return "http://" + net.JoinHostPort(cmp.Or(host, "localhost"), port)
}

// pageURL returns what to open first in an app that listens on addr: its
// welcome page, or the health route of an API, which has no page.
func pageURL(addr string, opts options) string {
	if opts.api {
		return appURL(addr) + "/health"
	}

	return appURL(addr)
}

// port returns the port of addr.
func port(addr string) string {
	_, p, _ := net.SplitHostPort(addr)

	return p
}

// taken reports whether a program answers on addr. It connects instead of
// listening, which a firewall would ask the user about.
func taken(ctx context.Context, addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}

	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(cmp.Or(host, "localhost"), port))
	if err != nil {
		return false
	}

	_ = conn.Close()

	return true
}

// freeAddr returns addr with the next port nothing answers on. After the last
// port it goes on at 1024, the first an ordinary user may listen on.
func freeAddr(ctx context.Context, addr string) string {
	host, port, _ := net.SplitHostPort(addr)
	n, err := net.LookupPort("tcp", port)
	if err != nil {
		n = 4000
	}

	for range 65535 {
		if n++; n > 65535 {
			n = 1024
		}

		if free := net.JoinHostPort(host, strconv.Itoa(n)); !taken(ctx, free) {
			return free
		}
	}

	return addr
}
