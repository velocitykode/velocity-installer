package main

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// checkFramework refuses a folder that is not a checkout of the framework's
// main module.
func checkFramework(dir string) error { return checkModuleDir(framework, dir) }

// checkModuleDir refuses a folder whose go.mod is missing or names a module
// other than mod.
func checkModuleDir(mod, dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return fmt.Errorf("%s is not %s: %w", dir, mod, err)
	}

	first, _, _ := strings.Cut(string(data), "\n")
	if strings.TrimSpace(first) != "module "+mod {
		return fmt.Errorf("%s is not %s: its go.mod is for %q", dir, mod, strings.TrimSpace(strings.TrimPrefix(first, "module")))
	}

	return nil
}

// appGoMod returns the template's go.mod as the app's: its module path, the
// framework modules the picked drivers need and no other, and each replace
// absolute. The framework is the local folder fw, or the one the template's
// own replace names, read from src. With neither it comes from its repo, at
// the commit the template names.
func appGoMod(gomod []byte, src, module, fw string, picked []driver) ([]byte, error) {
	// Check the template's own replaces, unless fw takes their place.
	if fw == "" {
		if err := checkReplaces(gomod, src); err != nil {
			return nil, err
		}
	}

	// Drop the lines of the framework's driver modules, and give the rest
	// absolute replaces.
	text := string(bytes.ReplaceAll(gomod, []byte(templateModule), []byte(module)))
	versions, replaced := map[string]string{}, false
	var b strings.Builder
	for line := range strings.Lines(text) {
		fields := strings.Fields(line)
		if len(fields) > 0 && (fields[0] == "require" || fields[0] == "replace") {
			fields = fields[1:]
		}

		// Keep the version the template names for each framework module.
		if len(fields) > 1 && fields[1] != "=>" {
			versions[fields[0]] = fields[1]
		}

		if len(fields) > 0 && strings.HasPrefix(fields[0], framework+"/") {
			continue
		}

		before, target, ok := strings.Cut(line, "=> ")
		replaced = replaced || ok && fields[0] == framework
		target = strings.TrimSpace(target)
		switch {
		case ok && fields[0] == framework && fw != "":
			line = before + "=> " + modPath(fw) + "\n"
		case ok && strings.HasPrefix(target, "."):
			target = filepath.Join(src, target)
			line = before + "=> " + modPath(target) + "\n"
			if fields[0] == framework {
				fw = target
			}
		}

		b.WriteString(line)
	}

	// Point a template without a replace at the local framework.
	if fw != "" && !replaced {
		fmt.Fprintf(&b, "\nreplace %s => %s\n", framework, modPath(fw))
	}

	// Name each module a picked driver needs, once.
	var mods []string
	var dbModule string
	for _, d := range picked {
		if strings.HasPrefix(d.module, framework+"/db/") {
			dbModule = d.module
		}

		if d.module != "" && !slices.Contains(mods, d.module) {
			mods = append(mods, d.module)
		}
	}

	for _, m := range mods {
		// Take the template's version, else the commit of the picked database's
		// driver, else the framework's. go mod tidy turns a commit into the
		// module's own version.
		if fw == "" {
			if v := cmp.Or(versions[m], commitOf(versions[dbModule]), commitOf(versions[framework])); v != "" {
				fmt.Fprintf(&b, "\nrequire %s %s\n", m, v)
			}

			continue
		}

		dir := filepath.Join(fw, filepath.FromSlash(strings.TrimPrefix(m, framework)))
		if err := checkModuleDir(m, dir); err != nil {
			return nil, err
		}

		fmt.Fprintf(&b, "\nrequire %s v0.0.0\n\nreplace %s => %s\n", m, m, modPath(dir))
	}

	return []byte(b.String()), nil
}

// pseudo is the end of a version that names a commit without a tag, such as
// v0.0.0-20261228085647-e77ffc86bd56: its time and the start of its hash.
var pseudo = regexp.MustCompile(`[-.][0-9]{14}-([0-9a-f]{12})$`)

// commitOf returns the commit version names, or "" for a tag. The framework's
// modules share a repo but not their versions, as each has its own tags.
func commitOf(version string) string {
	if m := pseudo.FindStringSubmatch(version); m != nil {
		return m[1]
	}

	return ""
}

// modPath returns dir as go.mod takes it: quoted when it holds a character
// that would end or split the path.
func modPath(dir string) string {
	if strings.ContainsAny(dir, " \t\"'`,()[]{}") || strings.Contains(dir, "//") {
		return strconv.Quote(dir)
	}

	return dir
}

// driversGo returns drivers.go: a blank import of each picked driver.
func driversGo(picked []driver) []byte {
	pkgs := make([]string, len(picked))
	for i, d := range picked {
		pkgs[i] = d.pkg
	}

	slices.Sort(pkgs)

	var b bytes.Buffer
	b.WriteString("// The drivers this app links; .env names the one each service uses.\npackage main\n\nimport (\n")
	for _, p := range pkgs {
		fmt.Fprintf(&b, "\t_ %q\n", p)
	}

	b.WriteString(")\n")

	return b.Bytes()
}

// checkReplaces refuses a go.mod whose replace lines point at a relative
// folder, read from template, that is not there or whose go.mod does not
// name the module replaced.
func checkReplaces(gomod []byte, template string) error {
	for line := range strings.Lines(string(gomod)) {
		mod, target, ok := replaceLine(line)
		if !ok {
			continue
		}

		dir := filepath.Join(template, target)
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err != nil {
			return fmt.Errorf("go.mod replaces %s with %s, which holds no go.mod: %w", mod, dir, err)
		}

		first, _, _ := strings.Cut(string(data), "\n")
		if strings.TrimSpace(first) != "module "+mod {
			return fmt.Errorf("go.mod replaces %s with %s, whose go.mod is for %q", mod, dir, strings.TrimSpace(strings.TrimPrefix(first, "module")))
		}
	}

	return nil
}

// replaceLine returns the module and the relative folder of a replace line
// of go.mod, in the block or the one-line form; ok is false for any other
// line.
func replaceLine(line string) (mod, target string, ok bool) {
	left, right, found := strings.Cut(line, "=>")
	target = strings.TrimSpace(right)
	if !found || !strings.HasPrefix(target, ".") {
		return "", "", false
	}

	fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(left), "replace"))
	if len(fields) == 0 {
		return "", "", false
	}

	return fields[0], target, true
}
