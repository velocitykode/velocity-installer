package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// publishedMod is the go.mod of a template that names its framework by
// commit: the main module and the drivers have versions of their own.
const publishedMod = `module example.com/velocity-app

go 1.27

require (
	go.vel.build/velocity v0.96.3-0.20261228085647-e77ffc86bd56
	go.vel.build/velocity/db/postgres v0.0.0-20261228091416-4d115991aaaa
	go.vel.build/velocity/db/sqlite v0.0.0-20261228091416-4d115991aaaa
)
`

// publish puts a fake template for each project type where velocity looks for
// the published ones, on the branch it takes. It points TMPDIR at a folder of
// the test's own, which it returns.
func publish(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, tpl := range map[string]string{"react": fakeTemplate(t), "api": fakeAPITemplate(t)} {
		if err := os.WriteFile(filepath.Join(tpl, "go.mod"), []byte(publishedMod), 0o644); err != nil {
			t.Fatal(err)
		}

		git(t, tpl, "checkout", "-q", "-b", templateBranch)
		git(t, tpl, "commit", "-q", "-am", "published")

		// The default branch is another one, with a file of its own.
		git(t, tpl, "checkout", "-q", "-b", "older", "HEAD~1")
		if err := os.WriteFile(filepath.Join(tpl, "older.txt"), nil, 0o644); err != nil {
			t.Fatal(err)
		}

		git(t, tpl, "add", "older.txt")
		git(t, tpl, "commit", "-q", "-m", "older")
		if err := os.Rename(tpl, filepath.Join(dir, "velocity-template-"+name)); err != nil {
			t.Fatal(err)
		}
	}

	setTemplates(t, "file://"+dir+"/velocity-template-")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	return tmp
}

// setTemplates makes velocity look for the published templates at url, also
// when the test runs it as a program.
func setTemplates(t *testing.T, url string) {
	t.Helper()
	old := templates
	templates = url
	t.Setenv(testTemplates, url)
	t.Cleanup(func() { templates = old })
}

// leftIn returns what is in dir.
func leftIn(t *testing.T, dir string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}

	return left
}

// TestDownload makes an app of each project type without --template and
// checks that it is the published branch, and that the download is gone.
func TestDownload(t *testing.T) {
	fakeTools(t)
	tmp := publish(t)
	for _, kind := range []string{"--react", "--api"} {
		t.Chdir(t.TempDir())

		var out lockedBuffer
		if err := run(t.Context(), []string{"new", "shop", kind, "--db", "sqlite", "--cache", "memory", "--no-start"}, newStdio(nil, &out, &out)); err != nil {
			t.Fatalf("%s: run = %v\n%s", kind, err, out.String())
		}

		_, err := os.Stat("shop/package.json")
		if pages := err == nil; pages != (kind == "--react") || !strings.Contains(out.String(), "✓ template") {
			t.Errorf("%s: pages = %v\n%s", kind, pages, out.String())
		}

		if _, err := os.Stat("shop/older.txt"); !os.IsNotExist(err) {
			t.Errorf("%s: it took another branch: %v", kind, err)
		}

		if got := readAll(t, "shop", "go.mod"); !strings.Contains(got, "require go.vel.build/velocity/db/sqlite v0.0.0-20261228091416-4d115991aaaa\n") || strings.Contains(got, "replace") || strings.Contains(got, "postgres") {
			t.Errorf("%s: go.mod = %s", kind, got)
		}

		if left := leftIn(t, tmp); len(left) > 0 {
			t.Errorf("%s: left %v", kind, left)
		}
	}
}

// TestDownloadFails checks a template that cannot be downloaded: nothing is
// made or left, and the way on is said. A build that fails is no fault of
// the user's.
func TestDownloadFails(t *testing.T) {
	log := fakeTools(t)
	tmp := publish(t)
	good := templates
	setTemplates(t, "file://"+t.TempDir()+"/gone-")
	t.Chdir(t.TempDir())

	var out lockedBuffer
	err := run(t.Context(), flags, newStdio(nil, &out, &out))
	if exitCode(err) != 1 || strings.Count(out.String(), "✗ template") != 1 {
		t.Errorf("run = %v\n%s", err, out.String())
	}

	for _, want := range []string{"The template comes from " + templates + "react. Check the network first.", "Nothing was made. Run it again with:\n", "velocity new shop --react --db postgres --cache memory\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}

	if left := append(leftIn(t, "."), leftIn(t, tmp)...); len(left) > 0 {
		t.Errorf("left %v", left)
	}

	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Error("it went on")
	}

	setTemplates(t, good)
	t.Setenv("FAIL", "go build")
	out = lockedBuffer{}
	if err := run(t.Context(), flags, newStdio(nil, &out, &out)); err == nil || !strings.Contains(out.String(), "please report it at "+templates+"react/issues.") || strings.Contains(out.String(), tmp) {
		t.Errorf("run = %v\n%s", err, out.String())
	}

	if left := append(leftIn(t, "."), leftIn(t, tmp)...); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// TestTerminalDownloadCancelled checks Ctrl+C while the template downloads:
// it is said once, git and its child end, and nothing is left.
func TestTerminalDownloadCancelled(t *testing.T) {
	log := fakeTools(t)
	tmp := publish(t)
	group := filepath.Join(t.TempDir(), "group")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	// Let git hang when it fetches.
	slow := "#!/bin/sh\ncase \"$*\" in *\" fetch \"*) (trap '' INT TERM; sleep 60) & echo $$ > '" + group + "'; sleep 60 ;; esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "git"), []byte(slow), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(t.TempDir())
	term := onTerminal(t, flags...)
	for end := time.Now().Add(20 * time.Second); groupOf(group) == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}

	term.press(ctrlC)
	code, out := term.exit()
	if code != 130 || strings.Count(out, "cancelled") != 1 || !strings.Contains(out, "Nothing was made.") || strings.Contains(out, "Check the network") {
		t.Errorf("exit %d:\n%s", code, out)
	}

	if pid := groupOf(group); pid == 0 || !groupGone(pid) {
		t.Error("git runs on")
	}

	if left := append(leftIn(t, "."), leftIn(t, tmp)...); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// TestFrameworkVersions checks the framework modules in go.mod: the versions
// the template names, the database driver's commit for a driver it does not
// name, else the framework's, and a local framework in place of all.
func TestFrameworkVersions(t *testing.T) {
	fw := t.TempDir()
	fakeFramework(t, fw)
	drivers := map[string]string{"db": "sqlite", "cache": "memory", "storage": "s3", "session": "cookie"}
	const m = "go.vel.build/velocity"
	for _, tt := range []struct {
		name, gomod, fw string
		want            map[string]string
	}{
		{"commit", publishedMod, "", map[string]string{m: "v0.96.3-0.20261228085647-e77ffc86bd56", m + "/db/sqlite": "v0.0.0-20261228091416-4d115991aaaa", m + "/storage/s3": "4d115991aaaa"}},
		{"tag", strings.ReplaceAll(publishedMod, "v0.96.3-0.20261228085647-e77ffc86bd56", "v1.2.0"), "", map[string]string{m: "v1.2.0", m + "/db/sqlite": "v0.0.0-20261228091416-4d115991aaaa", m + "/storage/s3": "4d115991aaaa"}},
		{"driver tag", strings.ReplaceAll(publishedMod, "v0.0.0-20261228091416-4d115991aaaa", "v1.2.0"), "", map[string]string{m: "v0.96.3-0.20261228085647-e77ffc86bd56", m + "/db/sqlite": "v1.2.0", m + "/storage/s3": "e77ffc86bd56"}},
		{"local", publishedMod, fw, map[string]string{m: "v0.96.3-0.20261228085647-e77ffc86bd56", m + "/db/sqlite": "v0.0.0", m + "/storage/s3": "v0.0.0"}},
	} {
		picked, err := resolve(drivers, false)
		if err != nil {
			t.Fatal(err)
		}

		out, err := appGoMod([]byte(tt.gomod), t.TempDir(), "shop", tt.fw, picked)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}

		// Read the versions and the replaces.
		got, replaces := map[string]string{}, 0
		for line := range strings.Lines(string(out)) {
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			switch {
			case strings.HasPrefix(line, "replace "):
				replaces++
			case len(fields) == 2 && strings.HasPrefix(fields[0], m):
				got[fields[0]] = fields[1]
			}
		}

		if want := map[bool]int{true: 3}[tt.fw != ""]; !maps.Equal(got, tt.want) || replaces != want {
			t.Errorf("%s: %v with %d replaces, want %v with %d:\n%s", tt.name, got, replaces, tt.want, want, out)
		}
	}
}
