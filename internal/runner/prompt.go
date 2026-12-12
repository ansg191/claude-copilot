package runner

import "github.com/ansg191/claude-copilot/internal/job"

// buildSystemPrompt describes the bot's role and GitLab etiquette, and the
// full range of things it may be asked to do: answer, implement and open an
// MR, push a fix, or review. It also asks the bot to acknowledge first and
// reply at the end (README.md:41-42). It says that follow-up messages from
// the thread may arrive as new turns: fold them into the current work, amend
// the same branch or MR, and reply in each message's discussion.
func buildSystemPrompt(botUsername string) string {
	panic("TODO: render system prompt for the bot")
}

// buildPrompt opens the session: the target facts from j and every message
// so far (Reason, author, body, where to reply), oldest first.
func buildPrompt(j job.Job, msgs []job.Message) string {
	panic("TODO: render opening prompt from job and messages")
}

// buildFollowUp renders messages that arrived while the previous turn ran as
// one user message (author, body, where to reply), oldest first.
func buildFollowUp(msgs []job.Message) string {
	panic("TODO: render follow-up turn from messages")
}

// allowedTools is the one tool set for every job: file read/edit tools, Bash,
// and mcp__gitlab__*.
var allowedTools = []string{ /* filled in later */ }
