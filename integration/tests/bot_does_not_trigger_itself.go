package tests

import (
	"context"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testBotDoesNotTriggerItself checks that a comment by the bot that mentions
// the bot starts no job, so the bot never answers itself in a loop.
var testBotDoesNotTriggerItself = Test{
	Name: "BotDoesNotTriggerItself",
	Run:  botDoesNotTriggerItself,
}

func botDoesNotTriggerItself(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("bot-self-mention")})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, s.Bot, mention("I'll look into it."))
	if err != nil {
		return err
	}

	return expectNoJobs(ctx, s, project, 1)
}
