// Command velocity makes Velocity apps, with React pages or as a JSON
// API:
//
//	velocity new <name>
//	velocity new <name> --api
//
// It downloads the template, copies its files, writes the drivers picked, sets
// the app up and starts it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/velocitykode/prism"
)

// errUsage reports a command line velocity cannot run.
var errUsage = errors.New("bad usage")

// frameworkEnv names the variable that points new apps at a local framework
// checkout.
const frameworkEnv = "VELOCITY_FRAMEWORK_DIR"

// labelWidth is the columns a step's name takes; the longest is
// "bun run build".
const labelWidth = 13

// stdio is where a command asks and writes.
type stdio struct {
	// ui asks the questions and shows the steps and velocity's own lines, all
	// on err.
	ui *prism.Printer
	// out and err get what the app prints while it runs; err gets the usage
	// too.
	out, err io.Writer
	// verbose shows all that the tools of the steps print.
	verbose bool
}

// newStdio returns a stdio that reads answers from in when it is a terminal.
func newStdio(in *os.File, out, err io.Writer) stdio {
	ui := prism.New(prism.Config{In: in, Out: err, Err: err, Theme: prism.Theme{LabelWidth: labelWidth}})

	return stdio{ui: ui, out: out, err: err}
}

// shownError is an error the user has seen, so main does not print it.
type shownError struct{ error }

// Unwrap returns the error itself.
func (e shownError) Unwrap() error { return e.error }

// show prints err, unless the user has seen it, and returns it as seen.
func (std stdio) show(err error) error {
	if _, ok := errors.AsType[shownError](err); ok || err == nil {
		return err
	}

	std.ui.Error(err.Error())

	return shownError{err}
}

// usage is the help the command prints.
const usage = `Usage:
  velocity new <name> [flags]

Makes a Velocity app in the folder <name>, then runs git init,
go mod tidy, bun install, the frontend build, go build and db migrate,
and starts it. An API has no frontend, so it needs no bun.

Project type (asked when not given):
  --react             React full-stack: sign up, sign in, sign out and a
                      dashboard. The default.
  --api               JSON API with a health route, no pages and no sign in.

Drivers (database and cache are asked when not given):
  --db <name>         sqlite or postgres. A missing Postgres database on this
                      machine is made.
  --cache <name>      memory or redis.
  --storage <name>    local, the default, or s3: set STORAGE_BUCKET and
                      STORAGE_REGION in the app's .env.
  --session <name>    cookie, the default, or file. Not for an API.

  Without a terminal, as in a pipe or in CI, nothing is asked: React, sqlite
  and memory are taken unless a flag names another. Answers piped on stdin
  are not read.

Other:
  --module <path>     The app's Go module path. Default: <name>.
  --no-start          Write and set up the app, but do not start it.
  --verbose           Show all that each step's tool prints. Without it a step
                      shows its warnings, and the last lines when it fails.
  --template <dir>    A local template repo to copy, for work on a template.
                      Without it the template is downloaded from GitHub.

Environment:
  VELOCITY_FRAMEWORK_DIR   A local framework checkout; go.mod replaces
                           every framework module with its folder.
`

// options is what velocity new was asked for.
type options struct {
	// name is the app's name and folder.
	name string
	// module is its Go module path.
	module string
	// api makes a JSON API, not an app with React pages.
	api bool
	// typed is set when a flag says which of the two it is.
	typed bool
	// template is a local template repo; empty means the project type's own,
	// from GitHub.
	template string
	// drivers maps a service to the driver picked.
	drivers map[string]string
	// noStart stops before the app starts.
	noStart bool
	// verbose shows all that the steps print.
	verbose bool
	// args are velocity new's arguments, with the drivers picked since, so a
	// rerun asks nothing.
	args []string
}

// main runs the command line and exits with its code.
func main() {
	std := newStdio(os.Stdin, os.Stdout, os.Stderr)

	os.Exit(exitCode(std.show(run(context.Background(), os.Args[1:], std))))
}

// run runs the command args name, without the program name.
func run(ctx context.Context, args []string, std stdio) error {
	// Show the usage for no command, a help flag or an unknown command.
	switch {
	case len(args) == 0:
		fmt.Fprint(std.err, usage)
		return fmt.Errorf("%w: name a command: new", errUsage)
	case slices.Contains([]string{"-h", "-help", "--help", "help"}, args[0]):
		fmt.Fprint(std.err, usage)
		return nil
	case args[0] != "new":
		fmt.Fprint(std.err, usage)
		return fmt.Errorf("%w: unknown command %q", errUsage, args[0])
	}

	// Read the flags and the name.
	opts, err := parse(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(std.err, usage)
		return nil
	}

	if err != nil {
		return err
	}

	// Run it until it ends or a signal stops it.
	ctx, stop := watchSignals(ctx)
	defer stop()

	return newApp(ctx, &opts, std)
}

// parse reads velocity new's flags and name from args, in any order.
func parse(args []string) (options, error) {
	opts := options{drivers: map[string]string{}, args: slices.Clone(args)}

	// Declare the flags, one for each service among them.
	fs := flag.NewFlagSet("velocity new", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	react := fs.Bool("react", false, "")
	fs.BoolVar(&opts.api, "api", false, "")
	fs.BoolVar(&opts.noStart, "no-start", false, "")
	fs.BoolVar(&opts.verbose, "verbose", false, "")
	fs.StringVar(&opts.module, "module", "", "")
	fs.StringVar(&opts.template, "template", "", "")
	for _, s := range services {
		fs.Func(s.name, "", func(v string) error {
			_, err := s.driver(v)
			opts.drivers[s.name] = v

			return err
		})
	}

	// Parse, taking each argument that is not a flag as a name.
	var names []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return opts, err
			}

			return opts, fmt.Errorf("%w: %w", errUsage, err)
		}

		if fs.NArg() == 0 {
			break
		}

		names = append(names, fs.Arg(0))
		args = fs.Args()[1:]
	}

	// Check the project type. Only an app with pages has sessions.
	opts.typed = *react || opts.api || opts.drivers["session"] != ""
	switch {
	case *react && opts.api:
		return opts, fmt.Errorf("%w: pick --react or --api, not both", errUsage)
	case opts.api && opts.drivers["session"] != "":
		return opts, fmt.Errorf("%w: an API has no sessions; leave out --session", errUsage)
	}

	// Check the name.
	if len(names) != 1 {
		return opts, fmt.Errorf("%w: velocity new takes one name, got %d", errUsage, len(names))
	}

	opts.name = names[0]
	if err := checkName(opts.name); err != nil {
		return opts, fmt.Errorf("%w: %w", errUsage, err)
	}

	// Settle the module path.
	if opts.module == "" {
		opts.module = opts.name
	}

	if err := checkModule(opts.module); err != nil {
		return opts, fmt.Errorf("%w: %w", errUsage, err)
	}

	return opts, nil
}

// namePattern is the form of an app name: lower case letters, digits and
// dashes, starting with a letter.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// stdNames are the top-level names of the Go standard library. A module
// named after one cannot import that package.
var stdNames = []string{
	"archive", "bufio", "builtin", "bytes", "cmp", "compress", "container", "context", "crypto", "database",
	"debug", "embed", "encoding", "errors", "expvar", "flag", "fmt", "go", "hash", "html", "image", "index",
	"internal", "io", "iter", "log", "maps", "math", "mime", "net", "os", "path", "plugin", "reflect", "regexp",
	"runtime", "slices", "sort", "strconv", "strings", "structs", "sync", "syscall", "testing", "text", "time",
	"unicode", "unique", "unsafe", "vendor", "weak",
}

// folders are the folders an app holds; the binary, built to ./<name>,
// cannot share a name with one.
var folders = []string{"database", "internal", "public", "resources", "storage"}

// checkName refuses an app name that cannot be the folder, the module and
// the binary.
func checkName(n string) error {
	switch {
	case !namePattern.MatchString(n):
		return fmt.Errorf("app name %q: use lower case letters, digits and dashes, starting with a letter", n)
	case slices.Contains(stdNames, n):
		return fmt.Errorf("app name %q: it is a Go standard library package", n)
	case slices.Contains(folders, n):
		return fmt.Errorf("app name %q: the app has a folder of that name", n)
	}

	return nil
}

// tools are the programs the steps run, and where each comes from.
var tools = map[string]string{"git": "https://git-scm.com", "go": "https://go.dev/dl", "bun": "https://bun.sh"}

// checkTools refuses to go on without each of names on PATH.
func checkTools(names ...string) error {
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			return fmt.Errorf("%s is not on PATH; install it from %s, then run velocity again", n, tools[n])
		}
	}

	return nil
}

// newApp asks what the flags left open, writes the app, sets it up and
// starts it.
func newApp(ctx context.Context, opts *options, std stdio) error {
	// Check the tools, the folder and the framework before asking anything.
	if err := checkTools("git", "go"); err != nil {
		return err
	}

	if err := checkEmpty(opts.name); err != nil {
		return err
	}

	fw := os.Getenv(frameworkEnv)
	if fw != "" {
		abs, err := filepath.Abs(fw)
		if err != nil {
			return err
		}

		if err := checkFramework(abs); err != nil {
			return fmt.Errorf("%s: %w", frameworkEnv, err)
		}

		fw = abs
	}

	// Ask for the project type no flag named, and check that a local template
	// is of that type. Only pages need bun.
	if err := askType(ctx, opts, std); err != nil {
		return err
	}

	if opts.template != "" {
		if err := checkType(opts.template, opts.api); err != nil {
			return err
		}
	}

	if !opts.api {
		if err := checkTools("bun"); err != nil {
			return fmt.Errorf("%w; an API, made with --api, needs no bun", err)
		}
	}

	// Ask for each driver no flag named.
	if err := askDrivers(ctx, opts, std); err != nil {
		return err
	}

	std.ui.Print("\nMaking " + opts.name + " with " + summary(opts.drivers, opts.api) + ".")
	std.ui.Newline()
	std.verbose = opts.verbose

	// Download the template, unless a local one is named.
	template := opts.template
	if template == "" {
		dir, remove, err := fetchTemplate(ctx, *opts, std)
		if err != nil {
			err = std.show(err)
			if !stopped(err) {
				std.ui.Print("\nThe template comes from " + templateURL(opts.api) + ". Check the network first.")
			}

			std.ui.Print("\nNothing was made. " + rerun(opts.name, again(opts.args)))

			return err
		}
		defer remove()

		template = dir
	}

	// Write the files.
	app, err := Install(Options{API: opts.api, Template: template, Dir: opts.name, Module: opts.module, Drivers: opts.drivers, Framework: fw})
	if err != nil {
		return err
	}

	defer app.made.close()

	// Set it up in the private folder, then move it into place. A failure
	// removes what velocity made, so a rerun starts over.
	means, err := setup(ctx, app, *opts, std)
	if err == nil {
		err = app.made.place(app.Dir)
	}

	if err != nil {
		err = std.show(err)
		left, rmErr := app.made.remove()
		if means != "" {
			std.ui.Print("\n" + means)
		}

		std.ui.Print("\n" + app.made.report(left, rmErr) + "\n\n" + rerun(app.Dir, again(opts.args)))
		if means != "" && !opts.verbose {
			std.ui.Print("\nAdd --verbose to see all that each step prints.")
		}

		return err
	}

	// Finish it in its folder; from here on the app is kept, also when a step
	// fails.
	if err := finish(ctx, app, *opts, std); err != nil {
		return err
	}

	if opts.noStart {
		std.ui.Print("\n" + opts.name + " is ready. " + startHint(ctx, *opts, "cd "+opts.name+" && "))
		return nil
	}

	return start(ctx, app.Dir, *opts, std)
}
