package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testWebhookFollowsBot checks that the bot adds its webhook to a project
// when it becomes a Developer there, and removes it when it leaves.
var testWebhookFollowsBot = Test{
	Name: "WebhookFollowsBot",
	Run:  webhookFollowsBot,
}

func webhookFollowsBot(ctx context.Context, s *stack.Stack) error {
	project, _, err := s.Admin.Projects.CreateProject(&gitlab.CreateProjectOptions{
		Name: new("webhook-follows-bot"),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("create project: %w", err)
	}

	err = s.AddMember(ctx, project, s.Bot, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	err = s.WaitForBotWebhook(ctx, project, true)
	if err != nil {
		return err
	}

	_, err = s.Admin.ProjectMembers.DeleteProjectMember(project.ID, s.Bot.ID, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("remove the bot from %s: %w", project.PathWithNamespace, err)
	}

	return s.WaitForBotWebhook(ctx, project, false)
}
