# Integration tests

These tests run against a real stack from `compose.yaml` (GitLab, Postgres
and the bot) rather than fakes.

```sh
bazel run //integration
```

The runner:

1. loads the bot's image, built from this source tree, into Docker;
2. starts GitLab and Postgres (a fresh GitLab takes a few minutes);
3. creates a `root` token with the `api` and `sudo` scopes, the bot's
   service account `@claude`, allows webhooks to local addresses, and adds
   a system hook to the bot, and nothing else;
4. starts the bot with that token and the system hook's secret token;
5. runs the tests listed in `tests/tests.go`, a few at a time;
6. removes the stack, volumes included.

The stack is a compose project of its own (`claude-copilot-integration`), so
it never touches the development stack's data. It uses the same ports,
though, so stop the development stack first (`docker compose stop`). As in
development, the host must resolve `host.docker.internal` (see
[Local development](../README.md#local-development)), and the docker sandbox
image (`SANDBOX_DOCKER_IMAGE`, default `sbx/claude`) must be in Docker.

Options go after `--`:

- `-run REGEXP` runs only the tests whose names match.
- `-parallel N` runs up to N tests at once (default 4); `-parallel 1` runs
  them one at a time.
- `-keep` leaves the stack running afterwards, to look around in.

When a test fails, the runner prints the bot's logs before it removes the
stack, so a failure in CI shows what the bot did.

## Claude Code

Some tests need the bot to run Claude Code. They are skipped unless
`ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN` is set in the shell; the
runner ignores `.env`. To use the credentials from `.env`:

```sh
set -a; source .env; set +a
bazel run //integration
```

These tests call the real API, so they cost money and take minutes.

## Writing a test

Put each test in a file of its own in `tests/` and add it to the list in
`tests/tests.go`. A test gets the running `stack.Stack`: an admin GitLab
client (`root`, with `sudo`), the bot's user, and the system hook's secret
token. It creates what it needs, such as users or a project the bot works in
(`Stack.CreateProject` in `stack/helpers.go`, which waits until the bot has
added its webhook), triggers the bot, and returns an error if what the bot
did is wrong.

Tests run at the same time on one stack and nothing is cleaned up between
them, so name what a test creates after the test, and check only that.
