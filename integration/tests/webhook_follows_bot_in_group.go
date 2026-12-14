package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testWebhookFollowsBotInGroup checks that when the bot joins a group, the
// group's projects get its webhook, those made later too, and that they
// lose it when the bot leaves the group.
var testWebhookFollowsBotInGroup = Test{
	Name: "WebhookFollowsBotInGroup",
	Run:  webhookFollowsBotInGroup,
}

func webhookFollowsBotInGroup(ctx context.Context, s *stack.Stack) error {
	group, _, err := s.Admin.Groups.CreateGroup(&gitlab.CreateGroupOptions{
		Name: new("webhook-group"),
		Path: new("webhook-group"),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("create group: %w", err)
	}

	before, err := createGroupProject(ctx, s, group, "webhook-group-before")
	if err != nil {
		return err
	}

	_, _, err = s.Admin.GroupMembers.AddGroupMember(group.ID, &gitlab.AddGroupMemberOptions{
		UserID:      new(s.Bot.ID),
		AccessLevel: new(gitlab.DeveloperPermissions),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("add the bot to the group: %w", err)
	}

	err = s.WaitForBotWebhook(ctx, before, true)
	if err != nil {
		return err
	}

	after, err := createGroupProject(ctx, s, group, "webhook-group-after")
	if err != nil {
		return err
	}

	err = s.WaitForBotWebhook(ctx, after, true)
	if err != nil {
		return err
	}

	_, err = s.Admin.GroupMembers.RemoveGroupMember(group.ID, s.Bot.ID, nil, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("remove the bot from the group: %w", err)
	}

	for _, project := range []*gitlab.Project{before, after} {
		err = s.WaitForBotWebhook(ctx, project, false)
		if err != nil {
			return err
		}
	}

	return nil
}

// createGroupProject creates a project named name in group.
func createGroupProject(ctx context.Context, s *stack.Stack, group *gitlab.Group, name string) (*gitlab.Project, error) {
	project, _, err := s.Admin.Projects.CreateProject(&gitlab.CreateProjectOptions{
		Name:        new(name),
		NamespaceID: new(group.ID),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("create project %s: %w", name, err)
	}

	return project, nil
}
