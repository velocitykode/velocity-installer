package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// readAll returns the file name in dir.
func readAll(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// TestInstallPicks checks that the picked drivers, and no other, are in
// drivers.go, go.mod and both env files.
func TestInstallPicks(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "my-shop")
	picks := map[string]string{"db": "sqlite", "cache": "redis", "storage": "s3", "session": "cookie"}
	if _, err := installWith(Options{Template: fakeTemplate(t), Dir: dst, Drivers: picks}); err != nil {
		t.Fatal(err)
	}

	want := "// The drivers this app links; .env names the one each service uses.\npackage main\n\nimport (\n" +
		"\t_ \"go.vel.build/velocity/cache/redis\"\n\t_ \"go.vel.build/velocity/db/sqlite\"\n" +
		"\t_ \"go.vel.build/velocity/ratelimit/memory\"\n\t_ \"go.vel.build/velocity/session/cookie\"\n" +
		"\t_ \"go.vel.build/velocity/storage/s3\"\n)\n"
	if got := readAll(t, dst, "drivers.go"); got != want {
		t.Errorf("drivers.go = %s, want %s", got, want)
	}

	// The modules the template linked and the app does not are gone.
	gomod := readAll(t, dst, "go.mod")
	for _, m := range []string{"db/sqlite", "storage/s3"} {
		if !strings.Contains(gomod, "require go.vel.build/velocity/"+m+" v0.0.0") || !strings.Contains(gomod, "replace go.vel.build/velocity/"+m+" => /") {
			t.Errorf("go.mod does not name %s:\n%s", m, gomod)
		}
	}

	if strings.Contains(gomod, "db/postgres") {
		t.Errorf("go.mod names db/postgres:\n%s", gomod)
	}

	// Both env files hold the picks and what they need.
	for _, name := range []string{".env", ".env.example"} {
		env := readAll(t, dst, name)
		for _, line := range []string{
			`APP_NAME="my-shop"`, "DB_URL=sqlite://database/app.db", "CACHE_DRIVER=redis\nCACHE_URL=redis://127.0.0.1:6379/0", "SESSION_DRIVER=cookie",
			"STORAGE_DRIVER=s3\nSTORAGE_BUCKET=my-shop-files\nSTORAGE_REGION=us-east-1",
		} {
			if !strings.Contains(env, line+"\n") {
				t.Errorf("%s has no %q:\n%s", name, line, env)
			}
		}
	}

	// The key is 32 bytes, in .env alone; the binary is not for git.
	_, key, _ := strings.Cut(readAll(t, dst, ".env"), "APP_KEY=")
	key, _, _ = strings.Cut(key, "\n")
	if b, err := base64.StdEncoding.DecodeString(key); err != nil || len(b) != 32 {
		t.Errorf("APP_KEY = %d bytes, %v", len(b), err)
	}

	if !strings.Contains(readAll(t, dst, ".env.example"), "APP_KEY=\n") {
		t.Error(".env.example holds a key")
	}

	if got := readAll(t, dst, ".gitignore"); got != ".env\n/my-shop\n" {
		t.Errorf(".gitignore = %q", got)
	}
}

// TestInstallPostgres checks the database URL names the app's database.
func TestInstallPostgres(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "my-shop")
	picks := map[string]string{"db": "postgres", "cache": "memory", "storage": "local", "session": "file"}
	if _, err := installWith(Options{Template: fakeTemplate(t), Dir: dst, Drivers: picks}); err != nil {
		t.Fatal(err)
	}

	if env := readAll(t, dst, ".env"); !strings.Contains(env, "\nDB_URL=postgres://127.0.0.1:5432/my_shop?sslmode=disable\n") || strings.Contains(env, "sqlite") {
		t.Errorf(".env = %s", env)
	}
}

// TestInstallFramework checks that a framework folder takes the place of
// the template's own, whose replaces then need not be there.
func TestInstallFramework(t *testing.T) {
	tpl := fakeTemplate(t)
	if err := os.RemoveAll(filepath.Join(filepath.Dir(tpl), "velocity")); err != nil {
		t.Fatal(err)
	}

	fw := filepath.Join(t.TempDir(), "my framework")
	fakeFramework(t, fw)
	dst := filepath.Join(t.TempDir(), "shop")
	if _, err := installWith(Options{Template: tpl, Dir: dst, Drivers: defaults, Framework: fw}); err != nil {
		t.Fatal(err)
	}

	gomod := readAll(t, dst, "go.mod")
	for _, line := range []string{`go.vel.build/velocity => "` + fw + `"`, `go.vel.build/velocity/db/sqlite => "` + fw + `/db/sqlite"`} {
		if !strings.Contains(gomod, line) {
			t.Errorf("go.mod has no %q:\n%s", line, gomod)
		}
	}

	if err := checkFramework(t.TempDir()); err == nil {
		t.Error("checkFramework of an empty folder passed")
	}
}

// TestInstallRefusesPick checks that a missing or unknown driver, and s3 on
// a template without its settings, are refused before anything is written.
func TestInstallRefusesPick(t *testing.T) {
	tpl := fakeTemplate(t)
	dst := filepath.Join(t.TempDir(), "shop")
	for _, picks := range []map[string]string{nil, {"db": "mysql", "cache": "memory", "storage": "local", "session": "file"}} {
		if _, err := installWith(Options{Template: tpl, Dir: dst, Drivers: picks}); err == nil {
			t.Errorf("Install with %v passed", picks)
		}
	}

	if err := os.WriteFile(filepath.Join(tpl, "config.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	git(t, tpl, "commit", "-q", "-am", "no bucket")
	s3 := map[string]string{"db": "sqlite", "cache": "memory", "storage": "s3", "session": "file"}
	if _, err := installWith(Options{Template: tpl, Dir: dst, Drivers: s3}); err == nil || !strings.Contains(err.Error(), "STORAGE_BUCKET") {
		t.Errorf("Install with s3 = %v, want refused", err)
	}

	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Errorf("a refused install left a folder: %v", err)
	}
}

// TestQuoteEnv checks each name is quoted so the framework reads it back,
// and that one .env cannot hold is refused.
func TestQuoteEnv(t *testing.T) {
	for name, want := range map[string]string{
		"my shop # 1": `"my shop # 1"`, "$HOME": `"$HOME"`, `a\b`: `"a\b"`, "it's": `"it's"`, `say "hi"`: `'say "hi"'`,
	} {
		if got, err := quoteEnv(name); err != nil || got != want {
			t.Errorf("quoteEnv(%q) = %s, %v; want %s", name, got, err, want)
		}
	}

	for _, name := range []string{"a\nAPP_KEY=x", `it's "x"`} {
		if _, err := quoteEnv(name); err == nil {
			t.Errorf("quoteEnv(%q) passed", name)
		}
	}
}

// TestSetEnv checks where a setting goes: its line, its comment, under
// another, or the end.
func TestSetEnv(t *testing.T) {
	const text = "A=1\n# B=2\nC=3"
	for _, tt := range []struct{ key, after, want string }{
		{"A", "", "A=x\n# B=2\nC=3\n"},
		{"B", "A", "A=1\nB=x\nC=3\n"},
		{"D", "A", "A=1\nD=x\n# B=2\nC=3\n"},
		{"D", "", "A=1\n# B=2\nC=3\nD=x\n"},
	} {
		if got := setEnv(text, tt.key, "x", tt.after); got != tt.want {
			t.Errorf("setEnv(%s after %q) = %q, want %q", tt.key, tt.after, got, tt.want)
		}
	}
}

// TestServices checks the drivers each service offers and which are asked
// about.
func TestServices(t *testing.T) {
	for i, want := range [][]string{{"sqlite", "postgres"}, {"memory", "redis"}, {"local", "s3"}, {"cookie", "file"}} {
		if got := services[i].names(); !slices.Equal(got, want) {
			t.Errorf("%s drivers = %v, want %v", services[i].name, got, want)
		}
	}

	for _, s := range services {
		if asked := s.question != ""; asked != (s.name == "db" || s.name == "cache") {
			t.Errorf("%s asked about = %v", s.name, asked)
		}
	}
}
