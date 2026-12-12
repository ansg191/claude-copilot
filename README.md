# claude-copilot

A self-hosted AI teammate for GitLab, powered by Claude.

claude-copilot runs as its own user account on your GitLab instance. Mention
it in an issue, merge request, or comment and it does the work a human teammate
would: it writes code and opens a merge request, reviews changes, answers
questions about the codebase, and follows up on feedback. It is an open
alternative to GitLab Duo.

> **Status:** early development. Nothing below is guaranteed to work yet; this
> README describes what the project is building toward.

## How it works

1. You create a bot account (for example `@claude`) on GitLab and give it
   access to your projects.
2. claude-copilot receives webhook events from GitLab.
3. When someone mentions the bot, assigns it to an issue, or requests its
   review, claude-copilot reads the surrounding context: the issue or MR, the
   discussion thread, the diff, and the repository.
4. It starts a Claude agent in an isolated workspace with a checkout of the
   repository and the tools it needs.
5. The agent acts through the GitLab API as the bot user: it comments, pushes
   branches, opens merge requests, and leaves review comments.

Because it acts through a normal user account, everything it does shows up in
GitLab's usual history, permissions, and audit log.

## What it can do

| Trigger | What happens |
| --- | --- |
| `@claude implement this` on an issue | Creates a branch, writes the change, runs tests, and opens an MR that links back to the issue. |
| Assigning the bot to an issue | Same as above, without needing a comment. |
| Requesting the bot as a reviewer | Reviews the MR and leaves inline comments and a summary. |
| `@claude` in an MR review thread | Answers the question, or pushes a fix for the comment to the MR branch. |
| `@claude why does X happen?` anywhere | Investigates the code and replies in the thread. |
| CI failure on the bot's own MR | Reads the job logs and pushes a fix. |

The bot replies in the thread where it was mentioned. For longer tasks it posts
an acknowledgement first and updates that comment as it makes progress.

## Supported platforms

- GitLab (gitlab.com and self-managed)

GitHub is not supported yet.

## Building

The project is written in Go and built with Bazel.

```sh
bazel build //cmd/claude-copilot
bazel run //cmd/claude-copilot
```

Plain Go tooling also works:

```sh
go build ./cmd/claude-copilot
```

After adding or changing Go dependencies, regenerate the Bazel build files:

```sh
bazel run //:gazelle
```

## Configuration

_To be written._ Configuration will cover:

- GitLab connection: instance URL, bot account token, and webhook secret.
- Anthropic API key and model selection.
- Which projects or groups the bot answers in.
- Who may trigger the bot (for example, only project members).
- Workspace sandboxing and resource limits.

## Security

claude-copilot executes code from the repositories it works on, and it acts
with the permissions of its bot account. Before deploying it:

- Give the bot account the least access it needs. Don't make it an
  owner or admin.
- Run agent workspaces in a sandbox, isolated from the host and from each
  other.
- Restrict who can trigger the bot. A mention from an outside contributor
  should not be able to make it push code or reveal secrets.
- Treat issue and MR content as untrusted input. It may contain prompt
  injection.
- Require human approval before the bot's MRs are merged.

## Contributing

Issues and merge requests are welcome. The project is young, so open an issue
to discuss larger changes before starting on them.

## License

_To be decided._
