package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// templateModule is the module path the template is written under; Install
// gives the app its own.
const templateModule = "example.com/velocity-app"

// Options says which app to make, from what and where.
type Options struct {
	// API says the template is a JSON API, not an app with pages.
	API bool
	// Template is the template repo to copy.
	Template string
	// Dir is the app's folder, which must not exist or be empty.
	Dir string
	// Module is the app's Go module path. Empty means the folder's name.
	Module string
	// Drivers maps each service's name to the driver picked for it.
	Drivers map[string]string
	// Framework is a local framework checkout go.mod points at. Empty means
	// the one the template points at.
	Framework string
}

// App is a new app Install made.
type App struct {
	// Dir is where the app's folder goes, absolute. The app is in a private
	// folder beside it until place moves it there.
	Dir string
	// Module is its Go module path.
	Module string
	// made is what is in Dir because of velocity.
	made *made
}

// file is one file of the template as its last commit holds it.
type file struct {
	name string
	mode fs.FileMode
	data []byte
}

// Install copies the files of the template's last commit to a private folder
// beside opts.Dir and makes them the app: the module path rewritten, drivers.go and go.mod
// written for the drivers picked, and .env.example and .env for them too,
// .env with a fresh APP_KEY. It refuses a template or a pick it cannot use
// before it writes anything, and a failure after that removes what it wrote.
// The caller closes App.made.
func Install(opts Options) (app App, err error) {
	// Resolve the drivers.
	picked, err := resolve(opts.Drivers, opts.API)
	if err != nil {
		return App{}, err
	}

	// Settle the folder and the module path.
	abs, err := filepath.Abs(opts.Dir)
	if err != nil {
		return App{}, err
	}

	module := cmp.Or(opts.Module, filepath.Base(abs))
	if err := checkModule(module); err != nil {
		return App{}, err
	}

	// The app's name is the folder's; refuse one .env cannot hold.
	name, err := quoteEnv(filepath.Base(abs))
	if err != nil {
		return App{}, err
	}

	if err := checkEmpty(abs); err != nil {
		return App{}, err
	}

	// Read the template's last commit: the files git holds, so no build
	// output, node_modules, database or uncommitted change comes along.
	src, err := filepath.Abs(opts.Template)
	if err != nil {
		return App{}, err
	}

	files, err := committed(src)
	if err != nil {
		return App{}, err
	}

	// Check the framework go.mod points at, then write the app's own files.
	files, err = appFiles(files, src, name, module, opts, picked)
	if err != nil {
		return App{}, err
	}

	// Make the private folder, and take what was written away again if the
	// install fails.
	m, err := makeDir(abs)
	if err != nil {
		return App{}, err
	}

	defer func() {
		if err != nil {
			left, rmErr := m.remove()
			m.close()
			err = fmt.Errorf("%w\n%s", err, m.report(left, rmErr))
		}
	}()

	// Write each file.
	for _, f := range files {
		if err := m.write(f); err != nil {
			return App{}, err
		}
	}

	return App{Dir: abs, Module: module, made: m}, nil
}

// checkEmpty refuses a folder that holds anything, and a file or a link of
// that name.
func checkEmpty(dir string) error {
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return fmt.Errorf("%s is a file or a link; pick another name", dir)
	}

	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%s is not empty; pick another name or delete it", dir)
	}

	return nil
}

// appFiles returns the files the app starts with: the template's, which
// git listed from src, with the module path, package name, go.mod,
// drivers.go, .gitignore and env files made the app's own. name is the
// app's name as a quoted .env value. A tracked .env and
// what is for the template's repo alone are left out.
func appFiles(files []file, src, name, module string, opts Options, picked []driver) ([]file, error) {
	var out []file
	have := map[string]bool{}
	for _, f := range files {
		if secretEnv(f.name) || repoOnly(f.name) {
			continue
		}

		// Make the file the app's own.
		have[f.name] = true
		switch {
		case f.name == "go.mod":
			data, err := appGoMod(f.data, src, module, opts.Framework, picked)
			if err != nil {
				return nil, err
			}

			f.data = data
		case f.name == "drivers.go":
			f.data = driversGo(picked)
		case f.name == "config.go" && opts.Drivers["storage"] == "s3" && !bytes.Contains(f.data, []byte("STORAGE_BUCKET")):
			return nil, errors.New("this template has no STORAGE_BUCKET setting in config.go, so it cannot use s3; pick local")
		case strings.HasSuffix(f.name, ".go"):
			f.data = bytes.ReplaceAll(f.data, []byte(templateModule), []byte(module))
		case f.name == "package.json", f.name == "bun.lock":
			f.data = bytes.Replace(f.data, []byte(`"name": "velocity-app"`), []byte(`"name": "`+path.Base(module)+`"`), 1)
		case f.name == ".gitignore":
			f.data = slices.Concat(bytes.TrimRight(f.data, "\n"), []byte("\n/"+filepath.Base(opts.Dir)+"\n"))
		case f.name == ".env.example":
			example, env, err := appEnv(string(f.data), name, dbName(filepath.Base(opts.Dir)), opts.Drivers)
			if err != nil {
				return nil, err
			}

			f.data = []byte(example)
			out = append(out, file{name: ".env", mode: 0o600, data: []byte(env)})
		}

		out = append(out, f)
	}

	// Refuse a template without a file the picks go in.
	for _, n := range []string{"go.mod", "drivers.go", ".env.example"} {
		if !have[n] {
			return nil, fmt.Errorf("the template has no %s", n)
		}
	}

	return out, nil
}

// checkType refuses a template that is no API when api is set, and one that
// is when it is not. An app with pages has a package.json.
func checkType(template string, api bool) error {
	out, err := gitOut(template, nil, "ls-tree", "--name-only", "--full-tree", "HEAD", "package.json")
	if err != nil {
		return fmt.Errorf("list the template's last commit in %s: %w", template, err)
	}

	switch pages := len(out) > 0; {
	case api && pages:
		return fmt.Errorf("the template %s has a package.json, so it is not an API; leave out --api", template)
	case !api && !pages:
		return fmt.Errorf("the template %s has no package.json, so it has no pages; add --api for an API", template)
	}

	return nil
}

// checkModule refuses a module path Go would not take: empty, starting
// with a dash, with spaces or other characters outside a-z, A-Z, 0-9 and
// . _ ~ / -, or with an empty or dot segment.
func checkModule(m string) error {
	bad := m == "" || strings.HasPrefix(m, "-") || strings.Trim(m, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._~/-") != ""
	for seg := range strings.SplitSeq(m, "/") {
		bad = bad || seg == "" || seg == "." || seg == ".."
	}

	if bad {
		return fmt.Errorf("module path %q: use letters, digits and . _ ~ - between slashes, such as github.com/you/app", m)
	}

	return nil
}

// committed returns the files of dir's last commit. It lists them with git
// ls-tree and reads each blob with git cat-file --batch, plumbing that
// applies no filter, attribute or hook of the template. git runs with no
// system or global config, with fsmonitor and hooks turned off and no
// transport allowed.
func committed(dir string) ([]file, error) {
	// List the commit's entries.
	list, err := gitOut(dir, nil, "ls-tree", "-r", "-z", "--full-tree", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("list the template's last commit in %s: %w", dir, err)
	}

	entries, err := parseTree(list)
	if err != nil {
		return nil, err
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("%s has no committed files", dir)
	}

	// Read every blob in one cat-file run, in list order.
	var ids bytes.Buffer
	for _, e := range entries {
		ids.WriteString(e.oid + "\n")
	}

	out, err := gitOut(dir, &ids, "cat-file", "--batch")
	if err != nil {
		return nil, fmt.Errorf("read the template's files in %s: %w", dir, err)
	}

	return readBlobs(out, entries)
}

// gitOut runs git with args in dir, stdin as its input, and returns its
// output, with the config and environment that keep a template's own
// settings from running anything.
func gitOut(dir string, stdin io.Reader, args ...string) ([]byte, error) {
	all := append([]string{"-c", "core.fsmonitor=", "-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never", "-C", dir}, args...)
	cmd := exec.Command("git", all...)
	cmd.Env = gitEnv()
	cmd.Stdin = stdin

	// Say what git said, not only its exit status.
	out, err := cmd.Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && len(ee.Stderr) > 0 {
		return nil, fmt.Errorf("%w: %s", err, bytes.TrimSpace(ee.Stderr))
	}

	return out, err
}

// gitEnv returns the environment git runs with: velocity's own without its
// GIT_ variables, which could name another repo or add config, and with no
// system or global config, lazy fetch or transport.
func gitEnv() []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })

	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
}

// entry is a file git ls-tree lists: its path, mode and blob id.
type entry struct {
	name string
	mode fs.FileMode
	oid  string
}

// parseTree reads the output of git ls-tree -r -z. It takes regular files
// (modes 100644 and 100755) only, and refuses a link, a submodule, and a
// path that leaves the folder or names .git.
func parseTree(list []byte) ([]entry, error) {
	var entries []entry
	for rec := range strings.SplitSeq(strings.TrimRight(string(list), "\x00"), "\x00") {
		if rec == "" {
			continue
		}

		// Split "<mode> <type> <oid>\t<path>".
		meta, name, ok := strings.Cut(rec, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("read the template's file list: bad entry %q", rec)
		}

		var mode fs.FileMode
		switch {
		case !filepath.IsLocal(name) || slices.ContainsFunc(strings.Split(name, "/"), func(seg string) bool { return strings.EqualFold(seg, ".git") }):
			return nil, fmt.Errorf("template path %q is not a file of the template", name)
		case fields[0] == "100644":
			mode = 0o644
		case fields[0] == "100755":
			mode = 0o755
		default:
			return nil, fmt.Errorf("template file %s is not a regular file, such as a link or a submodule; refusing to copy it", name)
		}

		entries = append(entries, entry{name: name, mode: mode, oid: fields[2]})
	}

	return entries, nil
}

// readBlobs reads the output of git cat-file --batch for entries, in their
// order: for each, a "<oid> blob <size>" line, size bytes and a newline.
func readBlobs(out []byte, entries []entry) ([]file, error) {
	files := make([]file, 0, len(entries))
	for _, e := range entries {
		// Read the header and check it is the blob asked for.
		head, rest, ok := bytes.Cut(out, []byte("\n"))
		fields := strings.Fields(string(head))
		if !ok || len(fields) != 3 || fields[0] != e.oid || fields[1] != "blob" {
			return nil, fmt.Errorf("read the template's file %s: bad object header %q", e.name, head)
		}

		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size+1 > len(rest) {
			return nil, fmt.Errorf("read the template's file %s: bad size %q", e.name, fields[2])
		}

		files = append(files, file{name: e.name, mode: e.mode, data: rest[:size]})
		out = rest[size+1:]
	}

	return files, nil
}

// repoOnly reports whether rel is for the template's own repo and not for an
// app made from it: its license and its GitHub workflows.
func repoOnly(rel string) bool {
	return rel == "LICENSE" || strings.HasPrefix(rel, ".github/")
}

// secretEnv reports whether rel is a .env file other than .env.example,
// which holds a template's own secrets and is never copied.
func secretEnv(rel string) bool {
	name := filepath.Base(rel)

	return name != ".env.example" && (name == ".env" || strings.HasPrefix(name, ".env."))
}
