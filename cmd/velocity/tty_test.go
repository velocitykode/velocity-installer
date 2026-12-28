package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// asVelocity names the variable that makes the test binary run as velocity.
const asVelocity = "VELOCITY_TEST_MAIN"

// testTemplates names the variable that says where the binary, run as
// velocity, finds the published templates.
const testTemplates = "VELOCITY_TEST_TEMPLATES"

// TestMain runs velocity itself when a test starts the binary again, and
// keeps the tests off the user's own Postgres.
func TestMain(m *testing.M) {
	if os.Getenv(asVelocity) != "" {
		if url := os.Getenv(testTemplates); url != "" {
			templates = url
		}

		main()
	}

	// A createdb or psql without an address of its own must reach no server of
	// the user's, so point both at a port nothing listens on.
	for name, value := range map[string]string{"PGHOST": "127.0.0.1", "PGPORT": "1"} {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}

	os.Exit(m.Run())
}

// terminal is a velocity that runs on a pseudo-terminal of its own, so keys
// reach it as they do from a keyboard.
type terminal struct {
	t      *testing.T
	cmd    *exec.Cmd
	keys   *os.File
	screen lockedBuffer
	ended  chan error
}

// onTerminal starts velocity with args on a terminal.
func onTerminal(t *testing.T, args ...string) *terminal {
	t.Helper()
	term := &terminal{t: t, cmd: exec.Command(os.Args[0], args...), ended: make(chan error, 1)}
	term.cmd.Env = append(os.Environ(), asVelocity+"=1", "TERM=xterm-256color", "CI=", "NO_COLOR=1")

	keys, err := pty.StartWithSize(term.cmd, &pty.Winsize{Cols: 100, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}

	term.keys = keys
	go func() {
		// Read until the terminal closes, then take the exit.
		buf := make([]byte, 4096)
		for {
			n, err := keys.Read(buf)
			_, _ = term.screen.Write(buf[:n])
			if err != nil {
				break
			}
		}

		term.ended <- term.cmd.Wait()
	}()

	t.Cleanup(func() {
		_ = term.cmd.Process.Kill()
		_ = keys.Close()
	})

	return term
}

// see waits until the terminal got want.
func (term *terminal) see(want string) {
	term.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if strings.Contains(term.screen.String(), want) {
			return
		}
	}

	term.t.Fatalf("never saw %q in\n%q", want, term.screen.String())
}

// press types keys.
func (term *terminal) press(keys string) {
	term.t.Helper()
	if _, err := term.keys.WriteString(keys); err != nil {
		term.t.Fatal(err)
	}
}

// exit waits for velocity to end and returns its exit code and output.
func (term *terminal) exit() (int, string) {
	term.t.Helper()
	select {
	case <-term.ended:
	case <-time.After(20 * time.Second):
		term.t.Fatalf("velocity did not end:\n%q", term.screen.String())
	}

	return term.cmd.ProcessState.ExitCode(), term.screen.String()
}

// groupOf returns the process id in the file name, 0 while it has none.
func groupOf(name string) int {
	b, _ := os.ReadFile(name)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))

	return pid
}

// groupGone waits until no process of the group pid is left, and reports
// whether that happened.
func groupGone(pid int) bool {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if syscall.Kill(-pid, 0) == syscall.ESRCH {
			return true
		}
	}

	return false
}

const (
	down  = "\x1b[B"
	enter = "\r"
	ctrlC = "\x03"
)

// TestTerminalQuestions picks both drivers with the arrow keys and checks
// what is written, and that each question folds into one line.
func TestTerminalQuestions(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	t.Chdir(t.TempDir())

	term := onTerminal(t, "new", "shop", "--no-start", "--template", tpl)
	term.see("? Project type")
	term.press(enter)
	term.see("? Database")
	term.press(down + enter)
	term.see("? Cache")
	term.press(down + enter)
	code, out := term.exit()
	if code != 0 || !strings.Contains(out, "✓ Project type   Full stack (React)\r\n") || !strings.Contains(out, "✓ Database       postgres\r\n") || !strings.Contains(out, "✓ Cache          redis\r\n") {
		t.Errorf("exit %d:\n%s", code, out)
	}

	if env := readAll(t, "shop", ".env"); !strings.Contains(env, "\nDB_URL=postgres://") || !strings.Contains(env, "\nCACHE_DRIVER=redis\n") {
		t.Errorf(".env = %s", env)
	}
}

// TestTerminalAPI picks the API at the first question and checks that it is
// one, with no frontend step, and that a rerun after a failure asks nothing.
func TestTerminalAPI(t *testing.T) {
	tpl, log := fakeAPITemplate(t), fakeTools(t)
	for _, fail := range []string{"", "go build"} {
		t.Chdir(t.TempDir())
		t.Setenv("FAIL", fail)
		_ = os.Remove(log)

		term := onTerminal(t, "new", "shop", "--no-start", "--template", tpl)
		term.see("? Project type")
		term.press(down + enter)
		term.see("? Database")
		term.press(enter)
		term.see("? Cache")
		term.press(enter)
		code, out := term.exit()
		if (code != 0) != (fail != "") || !strings.Contains(out, "✓ Project type   API only (no frontend)\r\n") || strings.Contains(readAll(t, filepath.Dir(log), "log"), "bun") {
			t.Errorf("FAIL=%q: exit %d:\n%s", fail, code, out)
		}

		if again := strings.Contains(strings.ReplaceAll(out, "\r\n", " "), "--api --db sqlite --cache memory"); again != (fail != "") {
			t.Errorf("FAIL=%q: rerun named = %v:\n%s", fail, again, out)
		}
	}
}

// TestTerminalQuestionCancelled checks that Ctrl+C at a question exits 130,
// says so once and writes nothing.
func TestTerminalQuestionCancelled(t *testing.T) {
	tpl, log := fakeTemplate(t), fakeTools(t)
	t.Chdir(t.TempDir())

	term := onTerminal(t, "new", "shop", "--template", tpl)
	term.see("? Project type")
	term.press(enter)
	term.see("? Database")
	term.press(enter)
	term.see("? Cache")
	term.press(ctrlC)
	code, out := term.exit()
	if code != 130 || strings.Count(out, "cancelled") != 1 || !strings.HasSuffix(strings.TrimSpace(strings.TrimSuffix(out, "\x1b[?25h")), "cancelled") {
		t.Errorf("exit %d:\n%q", code, out)
	}

	if entries, _ := os.ReadDir("."); len(entries) > 0 {
		t.Errorf("left %v", entries)
	}

	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Error("a tool ran")
	}
}

// TestTerminalStepCancelled checks that Ctrl+C in a step, and a hang-up,
// stop the tool and what it started, remove the app and exit with the
// signal's code.
func TestTerminalStepCancelled(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	for sig, want := range map[syscall.Signal]int{syscall.SIGINT: 130, syscall.SIGTERM: 143, syscall.SIGHUP: 129} {
		t.Chdir(t.TempDir())
		group := filepath.Join(t.TempDir(), "group")
		t.Setenv("ALWAYS", "sleep 60 & echo $$ > '"+group+".new'; mv '"+group+".new' '"+group+"'; wait")

		term := onTerminal(t, append(flags, "--template", tpl)...)
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(group); err == nil {
				break
			}
		}

		// Ctrl+C comes from the keyboard, the others from outside.
		if sig == syscall.SIGINT {
			term.press(ctrlC)
		} else if err := term.cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}

		code, out := term.exit()
		if code != want || strings.Count(out, "cancelled") != 1 || !strings.Contains(out, "Removed the half-made app.") {
			t.Errorf("%v: exit %d:\n%q", sig, code, out)
		}

		if entries, _ := os.ReadDir("."); len(entries) > 0 {
			t.Errorf("%v: left %v", sig, entries)
		}

		// Nothing of the tool's process group runs on.
		if pid := groupOf(group); pid == 0 || !groupGone(pid) {
			t.Errorf("%v: the tool runs on", sig)
		}
	}
}

// TestTerminalBlockedCancelled checks Ctrl+C while bun is asked whose scripts
// it blocked: it is said once, and no child of bun runs on.
func TestTerminalBlockedCancelled(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	t.Chdir(t.TempDir())
	group := filepath.Join(t.TempDir(), "group")
	t.Setenv("ALWAYS", "echo 'Blocked 2 postinstalls. Run bun pm untrusted for details.'")
	t.Setenv("UNTRUSTED", "(trap '' INT TERM; sleep 60) & echo $$ > '"+group+"'; sleep 60")

	term := onTerminal(t, append(flags, "--template", tpl)...)
	for end := time.Now().Add(20 * time.Second); groupOf(group) == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}

	term.press(ctrlC)
	code, out := term.exit()
	if code != 130 || strings.Count(out, "cancelled") != 1 || !strings.Contains(out, "Removed the half-made app.") {
		t.Errorf("exit %d:\n%q", code, out)
	}

	if pid := groupOf(group); pid == 0 || !groupGone(pid) {
		t.Error("a child of bun runs on")
	}
}

// TestTerminalDatabaseCancelled checks Ctrl+C while a missing database is
// made: the commands it prints make the database before they migrate.
func TestTerminalDatabaseCancelled(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	t.Chdir(t.TempDir())
	group := filepath.Join(t.TempDir(), "group")
	t.Setenv("FAIL", "shop db migrate")
	t.Setenv("SAY", "(SQLSTATE 3D000)")
	t.Setenv("RUN", "echo $$ > '"+group+"'; sleep 60")

	term := onTerminal(t, "new", "shop", "--react", "--db", "postgres", "--cache", "memory", "--template", tpl)
	for end := time.Now().Add(20 * time.Second); groupOf(group) == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}

	term.press(ctrlC)
	code, out := term.exit()
	create, migrate := strings.Index(out, "  createdb -h 127.0.0.1 -p 5432 shop\r\n"), strings.Index(out, "  cd shop && ./shop db migrate\r\n")
	if code != 130 || create < 0 || migrate < create {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// TestReaderGone checks that velocity cleans up when what reads its output
// goes away, as head does.
func TestReaderGone(t *testing.T) {
	tpl := fakeTemplate(t)
	fakeTools(t)
	t.Chdir(t.TempDir())
	t.Setenv("ALWAYS", "sleep 1")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], append(flags, "--no-start", "--template", tpl)...)
	cmd.Env = append(os.Environ(), asVelocity+"=1")
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Leave after the first lines.
	_ = w.Close()
	_, _ = r.Read(make([]byte, 10))
	_ = r.Close()
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 128+int(syscall.SIGPIPE) {
		t.Errorf("exit = %v", cmd.ProcessState)
	}

	if entries, _ := os.ReadDir("."); len(entries) > 0 {
		t.Errorf("left %v", entries)
	}
}
