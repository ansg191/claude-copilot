package main

import "context"

// A test creates what it needs on the stack (users, projects, issues),
// triggers the bot, and checks what it did. It returns an error if a check
// fails.
//
// Tests run one at a time on the same stack, and nothing is cleaned up
// between them, so each test names what it creates after itself.
type test struct {
	name string
	// needsClaude marks a test where the bot runs Claude Code. It is skipped
	// unless ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN is set.
	needsClaude bool
	run         func(ctx context.Context, s *Stack) error
}

// tests lists every test. Each one is in a file of its own.
var tests = []test{}
