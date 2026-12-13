// Package tests holds the integration tests, one per file, and the list of
// them that the runner (integration/main.go) runs.
package tests

import (
	"context"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// A Test creates what it needs on the stack (users, projects, issues),
// triggers the bot, and checks what it did. Run returns an error if a check
// fails.
//
// Tests run one at a time on the same stack, and nothing is cleaned up
// between them, so each test names what it creates after itself.
type Test struct {
	Name string
	// NeedsClaude marks a test where the bot runs Claude Code. It is skipped
	// unless ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN is set.
	NeedsClaude bool
	Run         func(ctx context.Context, s *stack.Stack) error
}

// All lists every test.
var All = []Test{
	testReplyToMention,
}
