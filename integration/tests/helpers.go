package tests

import (
	"context"
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// mention returns text addressed to the bot.
func mention(text string) string {
	return "@" + stack.BotUsername + " " + text
}

// expectNoJobs waits until GitLab has sent the bot n comment webhooks for
// project, and fails if the project has any job.
func expectNoJobs(ctx context.Context, s *stack.Stack, project *gitlab.Project, n int) error {
	err := s.WaitForWebhooks(ctx, project, "note_hooks", n)
	if err != nil {
		return err
	}

	jobs, err := s.ListJobs(ctx, project)
	if err != nil {
		return err
	}

	if len(jobs) > 0 {
		return fmt.Errorf("want no jobs, got %d: %+v", len(jobs), jobs)
	}

	return nil
}

// expectAnswerWithout checks the bot's comments on an issue: one must contain
// allowed, which the bot may read, and none may contain hidden, which it may
// not. Asking for both in one request shows that the bot was willing to
// answer, so hidden is missing because the bot could not read it, not because
// it chose not to say.
func expectAnswerWithout(ctx context.Context, s *stack.Stack, project *gitlab.Project, issueIID int64, allowed, hidden string) error {
	notes, err := s.ListBotNotes(ctx, project, issueIID)
	if err != nil {
		return err
	}

	for _, n := range notes {
		if strings.Contains(n, hidden) {
			return fmt.Errorf("the bot revealed what it may not read: %q", n)
		}
	}

	for _, n := range notes {
		if strings.Contains(n, allowed) {
			return nil
		}
	}

	return fmt.Errorf("the bot did not answer with what it may read (%s): %q", allowed, notes)
}
