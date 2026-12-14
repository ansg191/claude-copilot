# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

claude-copilot is a self-hosted GitLab bot. It receives GitLab webhooks, queues
the jobs that address the bot in Postgres, and runs each job as a Claude Code
headless session in a sandbox. README.md is the user-facing spec: it describes
the security model (job tokens, Claude proxy, who can trigger) in detail, and
it is kept in step with the code.

## Commands

Go and Bazel (Bazelisk, version in `.bazelversion`). Bazel is the build of
record; CI runs only Bazel.

```sh
bazel build //...                              # also runs nogo (the linters): any finding fails the build
bazel test //...                               # all tests, including the ones that need Docker (see below)
bazel test //internal/trigger:trigger_test --test_filter='TestDetectJob'   # one test
bazel run //:gazelle                           # regenerate BUILD files; CI fails if they are stale
bazel run //cmd/claude-copilot                 # run the bot on the host (load .env first)
bazel run //cmd/claude-copilot:load            # build the image and load it into Docker
bazel run //integration                        # integration tests on a fresh compose stack
bazel run //integration -- -run 'Name' -parallel 1 -keep
```

Run `bazel run //:gazelle` after adding a Go file, an import, an embedded file
(templates, migrations) or a dependency. For a new module dependency, also
run `bazel mod tidy` to update the `use_repo` list in MODULE.bazel.

nogo runs the linters on every Go target as part of the build: the go vet
analyzers (`TOOLS_NOGO`), staticcheck's default SA checks
(`tools/lint/staticcheck/checks.bzl`) and those in `tools/lint/`
(`usetesting`, `modernize`, `wsl`, `gocritic`, `gocognit`), listed in the root
`BUILD.bazel`. Use `bazel build --keep_going //...` to see every finding at
once instead of stopping at the first package. A finding with a suggested
fix prints a `nogo.patch` to apply with `patch -p1`. Silence a false
positive with `//nolint:<analyzer> // why` on its line. Generated code (`sqlcdb`) is tagged
`no-nogo`, since it can't be fixed by hand.

A new linter is a package in `tools/lint/` that declares
`var Analyzer *analysis.Analyzer`, added to the nogo `deps`. Gazelle is itself
a Go binary checked by nogo, so write the new package's BUILD file by hand
before running gazelle.

Plain `go build ./...` / `go test ./...` also work, but only once the sqlc code
exists locally (Bazel generates it; the local copy is gitignored):

```sh
(cd internal/storage/postgres && go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate)
```

Rerun it after changing `queries.sql` or a migration.

Tests that start containers need a running Docker (OrbStack on this machine):
`//internal/storage/postgres:postgres_test` and the `docker`, `k8s` and
`openshell` sandbox tests. CI runs each in its own job.

Some tests are slow. The k8s test creates a kind cluster and installs
agent-sandbox. The openshell test starts an OpenShell gateway. Both pull
images on their first run. `//integration` boots a fresh GitLab, which takes
a few minutes before any test starts. Run these only when you change the code
they cover, and run them in the background (`run_in_background`) or with a
long timeout. To exclude them, run `bazel test //... -- -//internal/sandbox/k8s:k8s_test
-//internal/sandbox/openshell:openshell_test`. `bazel test` never runs
`//integration`, which is a binary.

The integration
tests need `host.docker.internal` to resolve to 127.0.0.1 on the host, the
`sbx/claude` image in Docker, and the dev compose stack stopped (same ports).
Tests that need Claude Code are skipped unless `ANTHROPIC_API_KEY` or
`CLAUDE_CODE_OAUTH_TOKEN` is set in the shell (the runner ignores `.env`; use
`set -a; source .env; set +a`). They call the real API.

Local dev stack: `docker compose up -d postgres`, then `bazel run
//tools:setup-gitlab` (one-time bootstrap of a fresh GitLab; it writes `.env`).

## Architecture

The flow of one request, all wired up in `cmd/claude-copilot/main.go`:

1. **`internal/webhook`**: `project.go` handles `/project-hook`. It checks the
   delivery's Standard Webhooks signature against the per-project signing
   token stored in Postgres, then calls `trigger.DetectJob`.
2. **`internal/trigger`**: pure function from a parsed GitLab event to a
   `job.Job` + `job.Message` (mention, assignment, review request). A failed
   pipeline takes two steps (`DetectFailedPipeline`, then
   `DetectPipelineJob` once the handler has fetched the merge request),
   because the event does not say who opened the MR or what its head is now.
   Test fixtures are JSON events in `testdata/`.
3. The handler asks GitLab (`internal/gitlabadmin`, with the admin token)
   whether the author may trigger the bot (Developer+) and for the clone URL.
   The clone URL always comes from the API, never from the webhook body.
   For a pipeline fix, the author is the MR's assignee. Storage numbers the
   fixes in a row and enforces `MAX_CI_FIXES` inside the submit
   transaction, under a lock on the target, so failures that arrive at once
   can't get past the limit.
4. **`internal/storage`** (interface) / **`storage/postgres`** (sqlc + pgx,
   goose migrations embedded): `SubmitMessage` appends to the active job of
   (target, author) or creates one. Invariants: one job per target+author is
   queued or running; one job per target is running.
5. **`internal/dispatch`**: worker goroutines `ClaimJob`, heartbeat the lease,
   run the job, `FinishJob`. Expired jobs are never re-claimed; every
   worker-side write returns `storage.ErrLeaseLost` if the job is no longer
   the worker's, and that is the whole fence.
6. **`internal/runner`**: `RunJob` creates a Claude proxy token, a scoped
   GitLab job token, and a sandbox; clones the repo into `repo/`; then loops:
   take the job's messages (`NextMessages`), send a prompt, await the turn.
   When no messages remain the job moves to `finishing` and later mentions
   start a new job. Prompts are `text/template`s in `runner/prompts/`
   (embedded). The orchestrator itself makes no GitLab calls: the agent
   acknowledges and replies through the GitLab MCP server.
7. **`internal/agent`**: runs `claude -p` with stream-json in/out as a
   long-lived session inside the sandbox. `buildArgs` holds the Claude-side
   hardening flags; keep them together.
8. **`internal/sandbox`**: `Provider`/`Sandbox`/`Process` interfaces, with
   implementations `local` (no isolation, dev only), `docker`, `k8s`
   (agent-sandbox warm pools via sandboxd) and `openshell`. Each loads its own
   config from env (`LoadConfig`). A new provider is a new package plus one
   case in `newSandboxProvider` in main.go. Read the interface comments
   before changing one: who closes stdout/stdin, and what `Wait` guarantees,
   are part of the contract.

Alongside the job flow:

- **`internal/projecthooks`** + `webhook/system.go`: the system hook
  (`/system-hook`) reports the bot joining or leaving projects and groups; the
  `Reconciler` adds or removes each project's webhook and its signing token.
  It also reconciles everything at startup and every `RECONCILE_INTERVAL`.
- **`internal/claudeproxy`**: optional HTTP proxy that keeps the real
  Anthropic credential out of sandboxes. Sandboxes get a per-job token that
  works only while the job's lease is live. Not used with `openshell`, which
  hides secrets itself.
- **`internal/logging`**: slog setup and a per-context logger. `HideSecrets`
  wraps the job's logger so its tokens appear as `[REDACTED]`. Log through
  `logging.Get(ctx)` inside a job so lines carry `job`/`target`/`author`.
- **`internal/config`**: service-wide env config. Sandbox-specific env lives
  in each sandbox package.
- **`integration/`**: a Go program, not `go test`. `stack/` brings up compose
  (GitLab, Postgres, the bot image); each test is a file in `tests/`
  registered in `tests/tests.go`. Tests share one stack and run in parallel,
  so each names what it creates after itself. See `integration/README.md`.
- **`deploy/claude-copilot`**: Helm chart (rules_helm, lint-tested in
  `bazel test`). **`tools/`**: setup script, sqlc toolchain rules, workspace
  status for image and chart stamping, and the nogo linters in `tools/lint/`.

### Security invariants to preserve

- `GITLAB_ADMIN_TOKEN` never enters a sandbox. A job gets only a short-lived
  bot token (`gitlabadmin.CreateJobToken`) that can change only the job's
  project and read only what both the bot and the asker can read
  (`readaccess.go`). MRs from forks get no `push_code`.
- Secrets reach sandboxes only through `sandbox.Spec.Secrets`, never through
  `StartRequest.Env` or command args.
- The repo is cloned into a subdirectory (`repoDir`) so it cannot supply
  `$HOME/.claude` settings to Claude Code.
- Only Developer+ members can trigger the bot. Everyone else is ignored
  without a reply.

## Coding style

- Keep code simple enough that someone with basic Go can read, explain and
  change it: short single-purpose functions, early returns, plain names,
  short comments that say why. Prefer the plain version over generics or
  clever tricks.
- Function names are verbs, unexported helpers and test helpers included
  (`makeSecrets`, `buildPrompt`, `makeOutcome`, not `secrets()` or `intPtr()`).
  On Go 1.26+, use `new(expr)` instead of pointer helpers.
- Avoid functions that return three or more values, such as
  `(string, []byte, error)`, unless there is no other way: the caller can't
  tell what each value means. Return a struct with named fields instead. A
  "found" bool becomes a not-found error (such as `storage.ErrNotFound`):
  write `findX() (string, error)`, not
  `findX() (value string, found bool, err error)`.
- Blank lines between statements follow
  [wsl](https://github.com/bombsimon/wsl/blob/main/CHECKS.md) with its default
  checks, which the build enforces. Read that page for the full rules. Besides
  the ones below, it wants a blank line above a `return` that ends a block of
  more than 2 lines, above every `var` (group several in one `var ( ... )`),
  and above an assignment unless the line above is also an assignment.
- Blocks never touch. Put a blank line after a block's closing `}` before the
  next statement (wsl doesn't check this one by default, but keep it), and a
  blank line before an `if`, `for`, `switch` or `select`, unless it is the
  first statement inside its own `{`. The other exception: the statement just
  before the block may stay attached if the block uses a variable that
  statement assigned, in its condition or first statement. This applies to
  every block, not only `if err != nil` checks:

  ```go
  val, err := DoOperation()
  if err != nil { // OK: uses err from the line above
      return err
  }

  val2, err := DoDiffOperation()
  if err != nil {
      return err
  }

  x := foo()
  if x > 0 { ... } // OK: uses x from the line above

  y := bar()
  if x > 0 { ... } // BAD: doesn't use y; needs a blank line above it
  ```
- Use `context.Background()` sparingly. A function that takes a context
  does I/O, so its context must come from the root context in `main` (which
  is cancelled on SIGINT/SIGTERM), passed down through the callers. Nothing
  may block forever. Cleanup that must outlive a cancelled context (destroy
  a sandbox, revoke a token, record an outcome) uses
  `context.WithTimeout(context.WithoutCancel(ctx), timeout)`, as
  `runner.RunJob` does: it keeps the logger and values, and still ends.
  Tests use `t.Context()`. It is cancelled just before `t.Cleanup` functions
  run, so a cleanup that needs a context uses
  `context.WithoutCancel(t.Context())` with a timeout.
- In a struct, put the fields a mutex protects directly after the mutex, and
  separate that group from the other fields with blank lines:

  ```go
  type Struct struct {
      unprotected string

      mu         sync.Mutex
      protected1 string
      protected2 string

      unprotected2 string
  }
  ```
- Interfaces are declared by the consumer (`webhook.Store`,
  `runner.TokenIssuer`) with a comment naming the concrete type that
  satisfies them.

### SQL

- Every SQL query in production (non-test) code goes in
  `internal/storage/postgres/queries.sql` as a named sqlc query, so that sqlc
  type-checks it against the migrations and generates its Go function. Don't
  write raw SQL strings with `Exec`/`Query` in `postgres.go`.
- Only `internal/storage/postgres` may import the generated `sqlcdb` package.
  Everything else goes through the `storage` interfaces and `job` types.

## Other conventions

- A behavior or config change usually also touches README.md, `.env.example`,
  `internal/config`, and the Helm chart's values/configmap. Keep them in step.
- `tools/setup-gitlab.sh` assumes a clean GitLab: write only the
  create-from-scratch path. Don't add cleanup or migration for earlier runs.
- Prose (docs, comments, commit messages) is plain and concrete: short words,
  no jargon, says what happens and why.
