package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// git runs git with args in dir, failing t on an error.
func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	all := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
	if out, err := exec.Command("git", all...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// fakeTemplate makes a git repo in a temp folder holding a small committed
// template, a framework folder beside it, and an untracked .env that Install
// must leave out.
func fakeTemplate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":       "module example.com/velocity-app\n\nrequire (\n\tgo.vel.build/velocity v0.0.0\n\tgo.vel.build/velocity/db/postgres v0.0.0\n)\n\nreplace (\n\tgo.vel.build/velocity => ../velocity\n\tgo.vel.build/velocity/db/postgres => ../velocity/db/postgres\n)\n",
		"drivers.go":   "package main\n\nimport _ \"go.vel.build/velocity/db/postgres\"\n",
		"config.go":    "package main\n\nconst bucket = \"STORAGE_BUCKET\"\n",
		".gitignore":   ".env\n",
		"main.go":      "package main\n\nimport _ \"example.com/velocity-app/internal/x\"\n",
		"package.json": "{\n  \"name\": \"velocity-app\"\n}\n",
		".env.example": "APP_NAME=Velocity\nSTORAGE_DRIVER=local\nSESSION_DRIVER=file\nAPP_KEY=\nDB_URL=sqlite://database/app.db\n",
		".env.local":   "APP_KEY=tracked-secret\n",
		"LICENSE":      "the template's\n",

		".github/workflows/ci.yml": "name: the template's\n",
	}
	for name, text := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The framework the replaces point at, beside the template.
	fakeFramework(t, filepath.Join(filepath.Dir(dir), "velocity"))

	git(t, dir, "init", "-q")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "template")

	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("APP_KEY=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	return dir
}

// fakeAPITemplate is fakeTemplate without the frontend and the sessions.
func fakeAPITemplate(t *testing.T) string {
	t.Helper()
	dir := fakeTemplate(t)
	if err := os.WriteFile(filepath.Join(dir, ".env.example"), []byte("APP_NAME=Velocity\nSTORAGE_DRIVER=local\nAPP_KEY=\nDB_URL=sqlite://database/app.db\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	git(t, dir, "rm", "-q", "package.json")
	git(t, dir, "commit", "-q", "-am", "api")

	return dir
}

// fakeFramework writes the go.mod of each framework module in dir.
func fakeFramework(t *testing.T, dir string) {
	t.Helper()
	for _, sub := range []string{"", "/db/sqlite", "/db/postgres", "/storage/s3"} {
		if err := os.MkdirAll(dir+sub, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir+sub, "go.mod"), []byte("module go.vel.build/velocity"+sub+"\n\ngo 1.27\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// defaults are the drivers velocity new picks when nothing names another.
var defaults = map[string]string{"db": "sqlite", "cache": "memory", "storage": "local", "session": "cookie"}

// install runs Install with the default drivers, then moves the app into
// place.
func install(template, dir, module string) (App, error) {
	return installWith(Options{Template: template, Dir: dir, Module: module, Drivers: defaults})
}

// installWith runs Install on opts, then moves the app into place.
func installWith(opts Options) (App, error) {
	app, err := Install(opts)
	if err != nil {
		return App{}, err
	}
	defer app.made.close()

	return app, app.made.place(app.Dir)
}

// TestInstall checks that the app gets its module path, absolute replace
// paths, its package name and a .env with a fresh key, and no untracked file.
func TestInstall(t *testing.T) {
	tpl := fakeTemplate(t)
	dst := filepath.Join(t.TempDir(), "shop")
	app, err := install(tpl, dst, "github.com/you/shop")
	if err != nil {
		t.Fatal(err)
	}

	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil {
			t.Fatal(err)
		}

		return string(b)
	}

	gomod := read("go.mod")
	if app.Module != "github.com/you/shop" || !strings.Contains(gomod, "module github.com/you/shop") || !strings.Contains(gomod, "=> "+filepath.Join(filepath.Dir(tpl), "velocity")) {
		t.Errorf("go.mod = %q", gomod)
	}

	if !strings.Contains(read("main.go"), `"github.com/you/shop/internal/x"`) || !strings.Contains(read("package.json"), `"name": "shop"`) {
		t.Error("module path or package name not rewritten")
	}

	env := read(".env")
	if !strings.Contains(env, "APP_NAME=\"shop\"\n") || strings.Contains(env, "APP_KEY=\n") || strings.Contains(env, "secret") {
		t.Errorf(".env = %q, want the example with the app's name and a fresh key", env)
	}

	if info, _ := os.Stat(filepath.Join(dst, ".env")); info.Mode().Perm() != 0o600 {
		t.Errorf(".env mode = %v, want 0600", info.Mode().Perm())
	}

	// A tracked .env.local stays behind, and so does what is for the template's
	// own repo.
	for _, name := range []string{".env.local", "LICENSE", ".github"} {
		if _, err := os.Stat(filepath.Join(dst, name)); !os.IsNotExist(err) {
			t.Errorf("%s was copied: %v", name, err)
		}
	}
}

// TestInstallRefusesLink checks that a tracked link in the template is
// refused, not followed.
func TestInstallRefusesLink(t *testing.T) {
	tpl := fakeTemplate(t)
	if err := os.Symlink("/etc/hosts", filepath.Join(tpl, "hosts")); err != nil {
		t.Fatal(err)
	}

	git(t, tpl, "add", "hosts")
	git(t, tpl, "commit", "-q", "-m", "link")

	dst := filepath.Join(t.TempDir(), "a")
	if _, err := install(tpl, dst, "x"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("Install with a link = %v, want refused", err)
	}

	// The folder it made is gone, so a rerun works.
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Errorf("folder left after a failed install: %v", err)
	}

	// An empty folder that was there before stays.
	empty := t.TempDir()
	if _, err := install(tpl, empty, "x"); err == nil {
		t.Fatal("Install with a link passed")
	}

	if _, err := os.Stat(empty); err != nil {
		t.Errorf("the folder that was there before is gone: %v", err)
	}
}

// TestInstallRefuses checks a folder that is not empty and bad module paths.
func TestInstallRefuses(t *testing.T) {
	tpl := fakeTemplate(t)
	if _, err := install(tpl, tpl, "x"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("Install into the template = %v", err)
	}

	for _, m := range []string{"has space", "a//b", "../x", "x;rm", "-x"} {
		if _, err := install(tpl, filepath.Join(t.TempDir(), "a"), m); err == nil || !strings.Contains(err.Error(), "module path") {
			t.Errorf("module %q: %v", m, err)
		}
	}
}

// TestInstallIgnoresRepoConfig checks that a template's own git config runs
// no command: an fsmonitor hook in it is turned off.
func TestInstallIgnoresRepoConfig(t *testing.T) {
	tpl := fakeTemplate(t)
	marker := filepath.Join(t.TempDir(), "ran")
	hook := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command("git", "-C", tpl, "config", "core.fsmonitor", hook).CombinedOutput(); err != nil {
		t.Fatalf("git config: %v: %s", err, out)
	}

	if _, err := install(tpl, filepath.Join(t.TempDir(), "a"), "x"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("the template's fsmonitor hook ran")
	}
}

// TestParseTreeRefuses checks that a link, a submodule, a path out of the
// template or into .git is refused, and that a bad entry is an error.
func TestParseTreeRefuses(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for _, rec := range []string{
		"120000 blob " + oid + "\thosts",
		"160000 commit " + oid + "\tsub",
		"100644 blob " + oid + "\t../go.mod",
		"100644 blob " + oid + "\t.git/config",
		"100644 blob " + oid + "\ta/.GIT/x",
		"100644 blob",
	} {
		if _, err := parseTree([]byte(rec + "\x00")); err == nil {
			t.Errorf("parseTree(%q) passed, want refused", rec)
		}
	}
}

// TestReadBlobsRefuses checks that cat-file output for another object, or
// shorter than its size, is an error.
func TestReadBlobsRefuses(t *testing.T) {
	e := []entry{{name: "a", oid: "aaa"}}
	for _, out := range []string{"bbb blob 1\nx\n", "aaa blob 9\nx\n", "aaa blob x\nx\n", "no header"} {
		if _, err := readBlobs([]byte(out), e); err == nil {
			t.Errorf("readBlobs(%q) passed", out)
		}
	}
}

// TestInstallRunsNoFilter checks that a template's smudge filter, set in its
// config and picked by its .gitattributes, never runs.
func TestInstallRunsNoFilter(t *testing.T) {
	tpl := fakeTemplate(t)
	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(tpl, ".gitattributes"), []byte("* filter=x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	git(t, tpl, "config", "filter.x.smudge", "touch "+marker+"; cat")
	git(t, tpl, "config", "filter.x.clean", "cat")
	git(t, tpl, "add", ".gitattributes")
	git(t, tpl, "commit", "-q", "-m", "filter")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the marker exists before Install")
	}

	if _, err := install(tpl, filepath.Join(t.TempDir(), "a"), "x"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("the template's smudge filter ran")
	}
}

// TestInstallCommitted checks that the app gets the committed content, not
// a change in the template's working tree.
func TestInstallCommitted(t *testing.T) {
	tpl := fakeTemplate(t)
	if err := os.WriteFile(filepath.Join(tpl, "main.go"), []byte("package main // uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "a")
	if _, err := install(tpl, dst, "x"); err != nil {
		t.Fatal(err)
	}

	if got, _ := os.ReadFile(filepath.Join(dst, "main.go")); strings.Contains(string(got), "uncommitted") {
		t.Errorf("main.go = %q, want the committed one", got)
	}
}

// TestInstallChecksFramework checks that a replace naming a missing folder,
// or a folder of another module, is refused before anything is written.
func TestInstallChecksFramework(t *testing.T) {
	for name, gomod := range map[string]string{
		"missing":      "module example.com/velocity-app\n\nreplace go.vel.build/velocity => ../nowhere\n",
		"other module": "module example.com/velocity-app\n\nreplace go.vel.build/velocity/db/sqlite => ../velocity\n",
	} {
		tpl := fakeTemplate(t)
		if err := os.WriteFile(filepath.Join(tpl, "go.mod"), []byte(gomod), 0o644); err != nil {
			t.Fatal(err)
		}

		git(t, tpl, "commit", "-q", "-am", name)
		dst := filepath.Join(t.TempDir(), "a")
		if _, err := install(tpl, dst, "x"); err == nil || !strings.Contains(err.Error(), "go.mod replaces") {
			t.Errorf("%s: Install = %v, want refused", name, err)
		}

		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Errorf("%s: folder written before the check: %v", name, err)
		}
	}
}
