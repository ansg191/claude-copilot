package tests

import (
	"context"
	"fmt"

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
