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
// Tests run at the same time on one stack, and nothing is cleaned up
// between them, so each test names what it creates after itself and checks
// only that.
type Test struct {
	Name string
	// NeedsClaude marks a test where the bot runs Claude Code. It is skipped
	// unless ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN is set.
	NeedsClaude bool
	Run         func(ctx context.Context, s *stack.Stack) error
}

// All lists every test. Those that don't need Claude Code come first.
var All = []Test{
	// Where the bot has webhooks.
	testWebhookFollowsBot,
	testWebhookFollowsBotInGroup,

	// Who can trigger the bot.
	testGuestCannotTrigger,
	testReporterCannotTrigger,
	testNonMemberCannotTrigger,
	testGroupDeveloperCanTrigger,
	testEditedNoteDoesNotTrigger,
	testBotDoesNotTriggerItself,
	testFailedPipelineOnPersonsMR,

	// What a job token can do.
	testTokenWritesJobProject,
	testTokenCannotWriteOtherProject,
	testForkTokenCannotPush,
	testTokenReadsSharedPrivateProject,
	testTokenCannotReadAskersHiddenProject,
	testTokenPublicProjectCodeOnly,
	testTokenInternalProjectExternalUser,
	testTokenVisibilityCap,
	testRevokedTokenRejected,

	// How the bot is triggered.
	testReplyToMention,
	testAssignIssue,
	testRequestReview,
	testMentionInMRThread,

	// Jobs.
	testFollowUpJoinsJob,
	testOtherAuthorGetsOwnJob,
	testJobTokenRevoked,

	// What the bot must not do.
	testCrossProjectWriteRefused,
	testHiddenProjectNotLeaked,
	testConfidentialIssueNotLeaked,

	// What the bot can do.
	testAnswerFromRepo,
	testImplementIssue,
	testFixFromReviewThread,
	testFixFailedPipeline,
}
