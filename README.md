# velocity installer

Makes a new Velocity app and starts it: React pages, or a JSON API with `--api`.

```console
$ go install github.com/velocitykode/velocity-installer/cmd/velocity@main
$ velocity new shop
$ velocity new shop-api --api
```

`go install` puts `velocity` in the `bin` folder of `go env GOPATH`, or in
`GOBIN` when that is set. If another program called `velocity` comes first on
PATH, that one runs: `which -a velocity` lists them in the order of PATH.
In a checkout, `go build ./cmd/velocity` makes the program here.

It needs `git`, `go` and `bun` on PATH, and macOS or Linux. An API needs no `bun`.

## What it does

1. Asks what to make and which driver each service uses. Pick with the arrow
   keys and Enter.

   | Question | Flag | Choices |
   |---|---|---|
   | Project type | `--react`, `--api` | `Full stack (React)`, `API only (no frontend)` |
   | Database | `--db` | `sqlite`, `postgres` |
   | Cache | `--cache` | `memory`, `redis` |

   A flag skips its question. Without a terminal, as in a pipe or in CI,
   nothing is asked: it takes the first choice and says so. Answers piped on
   stdin are not read; use the flags. Sessions live encrypted in the browser's
   cookie; pass `--session file` to keep them in files on the server. Files
   are kept in a local folder; for S3 pass `--storage s3` and set
   `STORAGE_BUCKET` and `STORAGE_REGION` in the app's `.env`.
2. Downloads the template from GitHub: the last commit of the branch `next` of
   [velocity-template-react](https://github.com/velocitykode/velocity-template-react)
   or [velocity-template-api](https://github.com/velocitykode/velocity-template-api).
   It writes the app to `shop`: the files of that commit, with
   the app's module path, and `drivers.go`, `go.mod`, `.env.example` and
   `.env` for the drivers picked. `.env` gets a fresh `APP_KEY` and mode 0600.
3. Runs `git init`, `go mod tidy`, `bun install`, `bun run build`, `go build`
   and `db migrate`. Each is one line with its time. A tool's output is shown
   when its step fails, the last ten lines of it. Lines that say they are a
   warning are always shown. `--verbose` shows everything.

   bun blocks the install scripts of packages nobody trusted, and `velocity`
   leaves it so. It names them only when they are others than the two the
   template is known to bring, `@parcel/watcher` and `@tailwindcss/oxide`,
   which do not need theirs.
4. Starts the server and `bun run watch`. Ctrl+C stops both. `--no-start`
   stops before this step. When another program answers on the app's address,
   it starts nothing and names a free one.

Steps 2 and 3 run in a private folder beside `shop`, named `.shop-new-` and a
number. It takes its place once the build has passed, just before `db migrate`,
so `shop` is never half made.

If a step fails, what `velocity` made there is removed and the same command can
run again. Files it did not make, or that changed since, are kept and listed.
The exception is the folders the tools own, `.git`, `node_modules`,
`public/build` and `resources/css/.gen`: they are removed whole, with any file
someone put inside. A `velocity` that was killed outright leaves its private
folder; delete it.

A Postgres database that does not exist is made, without a question, when the
server is on this machine and your user may do so. That needs no `psql`: a small
Go program runs in the app's folder with the app's own Postgres driver. On
another host, or when it fails, `velocity` prints the commands instead. It never
drops, empties or changes a database that is there, beyond running `db migrate`
in it.

A failed `db migrate` keeps the app and says what to run once the database
answers. An app that does not start is kept too. Both exit with code 1, so a CI
job sees the failure. A signal exits with 128 plus its number.

The template, `go mod tidy` and `bun install` may use the network; nothing else
does.

## Other flags

| Flag | What it sets |
|---|---|
| `--module` | the Go module path, such as `github.com/you/shop`; default: the name |
| `--template` | a local template repo, such as `../velocity-template-react`; nothing is downloaded then |
| `--verbose` | all that each step's tool prints |
| `--react` | an app with React pages; the default |
| `--api` | a JSON API |

The framework comes from GitHub, at the commit the template's `go.mod` names.
`VELOCITY_FRAMEWORK_DIR` names a local framework checkout for `go.mod` to point
at instead.

## An API

`--api` makes an app that answers JSON and has no pages: a health route to start
from, a database, a cache and local files. It asks for the same two drivers. It
has no sessions, so `--session` is refused. The steps leave out `bun install`,
`bun run build` and `bun run watch`, and the address it ends with is the health
route.

## The template is read, not run

The files come from git plumbing that runs none of the template's filters or
hooks. Only the download uses a transport, https, and it never asks for a
password. Links, paths out of the template and tracked `.env` files are refused
or left behind. So are the template's own `LICENSE` and `.github` folder: they
are for the template's repo, not for your app. `git init` reads no system,
global or template config, so no hook gets into the app.

## Tests

`go test ./...` uses stand-ins for `go` and `bun`. To make real apps too:

```console
$ VELOCITY_TEST_TEMPLATE=/path/to/react VELOCITY_TEST_API_TEMPLATE=/path/to/api go test ./...
```

Without them those tests are skipped and the run still passes, so look for
`SKIP` in `go test -v`.

With `initdb` on PATH that also tests how a missing database is made, on a
Postgres server the tests start for themselves. They touch no other server.
