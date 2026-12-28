package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// errMoved means the private folder is no longer the one velocity made.
var errMoved = errors.New("it was moved or replaced while velocity ran")

// made is the private folder an app is made in, and what velocity put in it.
// The user's own folder is not touched until the app is whole, and a failed
// run deletes what is noted here and nothing else.
type made struct {
	// dir is the private folder's path, and root the folder itself: root
	// stays the same folder when something else takes its path.
	dir  string
	root *os.Root
	// files are the files written, with what was written.
	files map[string][]byte
	// dirs are the folders made for them, a parent before its children.
	dirs []string
	// products are the paths the steps made, or rewrote.
	products []string
}

// makeDir makes a private folder beside target, with a random name, that its
// owner alone can open. The caller closes the result.
func makeDir(target string) (*made, error) {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp(parent, "."+filepath.Base(target)+"-new-")
	if err != nil {
		return nil, err
	}

	// Write through a root, so no path leaves the folder.
	root, err := os.OpenRoot(dir)
	if err != nil {
		_ = syscall.Rmdir(dir)
		return nil, err
	}

	return &made{dir: dir, root: root, files: map[string][]byte{}}, nil
}

// check returns errMoved when the folder's path does not lead to it.
func (m *made) check() error {
	here, err := m.root.Stat(".")
	if err != nil {
		return err
	}

	if there, err := os.Lstat(m.dir); err != nil || !os.SameFile(here, there) {
		return errMoved
	}

	return nil
}

// place moves the folder to target, which must not be there or be an empty
// folder: a rename takes nothing else's place.
func (m *made) place(target string) error {
	if err := m.check(); err != nil {
		return err
	}

	// Open it to others as a folder made the plain way is.
	mask := syscall.Umask(0)
	syscall.Umask(mask)
	if err := m.root.Chmod(".", fs.FileMode(0o755&^mask)); err != nil {
		return err
	}

	// The system call takes an empty folder's place; os.Rename refuses to.
	if err := syscall.Rename(m.dir, target); err != nil {
		return fmt.Errorf("%s was taken while velocity ran: %w", target, err)
	}

	m.dir = target

	return nil
}

// close closes the folder.
func (m *made) close() { _ = m.root.Close() }

// write writes f with its mode, making its folders. It refuses to write over
// a file.
func (m *made) write(f file) error {
	// Make the folders that are not there.
	for i, c := range f.name {
		if c != '/' {
			continue
		}

		switch err := m.root.Mkdir(f.name[:i], 0o755); {
		case err == nil:
			m.dirs = append(m.dirs, f.name[:i])
		case !errors.Is(err, fs.ErrExist):
			return err
		}
	}

	// Write the file.
	w, err := m.root.OpenFile(f.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.mode)
	if err != nil {
		return err
	}

	m.files[f.name] = f.data
	_, err = w.Write(f.data)

	return errors.Join(err, w.Close())
}

// claim notes the paths a step is about to make or rewrite. A path that is
// there already, and velocity did not write, is someone else's.
func (m *made) claim(paths []string) {
	for _, p := range paths {
		_, err := m.root.Lstat(p)
		if _, wrote := m.files[p]; wrote || errors.Is(err, fs.ErrNotExist) {
			m.products = append(m.products, p)
		}
	}
}

// remove deletes what velocity put in the folder: the files that are still
// as it wrote them, what the steps made, and the folders this leaves empty,
// the private folder itself among them. It returns what is left. When the
// folder's path leads elsewhere it returns errMoved and deletes nothing.
func (m *made) remove() ([]string, error) {
	if err := m.check(); err != nil {
		return nil, err
	}

	// Delete what the steps made.
	var errs []error
	for _, p := range m.products {
		errs = append(errs, m.root.RemoveAll(p))
	}

	// Delete each file no one changed.
	for name, data := range m.files {
		info, err := m.root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}

		if got, err := m.root.ReadFile(name); err == nil && (bytes.Equal(got, data) || cutShort(got, data)) {
			errs = append(errs, m.root.Remove(name))
		}
	}

	// Delete the folders this left empty; one that holds anything stays.
	for _, d := range slices.Backward(m.dirs) {
		if info, err := m.root.Lstat(d); err == nil && info.IsDir() {
			_ = m.root.Remove(d)
		}
	}

	left, err := m.left()
	errs = append(errs, err)

	// Rmdir takes an empty folder only, never a link.
	if len(left) == 0 && err == nil {
		errs = append(errs, syscall.Rmdir(m.dir))
	}

	return left, errors.Join(errs...)
}

// cutShort reports whether got is the start of data, which a write that
// failed leaves.
func cutShort(got, data []byte) bool { return len(got) < len(data) && bytes.HasPrefix(data, got) }

// left returns the files and the empty folders in the folder, a full folder
// velocity did not make by its own name alone.
func (m *made) left() ([]string, error) {
	var out []string
	err := fs.WalkDir(m.root.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		switch {
		case err != nil || p == ".":
			return err
		case e.IsDir() && slices.Contains(m.dirs, p):
			return nil
		case e.IsDir():
			out = append(out, p+"/")
			return fs.SkipDir
		}

		out = append(out, p)

		return nil
	})

	return out, err
}

// rerun returns how to make the app that was to go to target again with the
// command line cmd.
func rerun(target, cmd string) string {
	if checkEmpty(target) != nil {
		return "Pick another name, or move " + target + " away, then:\n  " + cmd
	}

	return "Run it again with:\n  " + cmd
}

// report returns what to tell the user after remove.
func (m *made) report(left []string, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("The half-made app was in %s and was not all removed: %v. Look there and delete what you do not need.", m.dir, err)
	case len(left) > 0:
		return fmt.Sprintf("These files are not velocity's, or changed since, so they were kept in %s:\n  %s", m.dir, strings.Join(paths(left), "\n  "))
	}

	return "Removed the half-made app."
}

// paths returns at most ten of left, and how many more there are.
func paths(left []string) []string {
	const most = 10
	out := slices.Clone(left[:min(len(left), most)])
	if n := len(left) - most; n > 0 {
		out = append(out, fmt.Sprintf("and %d more", n))
	}

	return out
}
