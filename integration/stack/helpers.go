package stack

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// CreateProject creates the project root/name with a README, makes the bot a
// Developer of it, and adds a webhook that sends its issue, comment and merge
// request events to the bot.
func (s *Stack) CreateProject(ctx context.Context, name string) (*gitlab.Project, error) {
	project, _, err := s.Admin.Projects.CreateProject(&gitlab.CreateProjectOptions{
		Name:                 new(name),
		InitializeWithReadme: new(true),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("create project %s: %w", name, err)
	}
	_, _, err = s.Admin.ProjectMembers.AddProjectMember(project.ID, &gitlab.AddProjectMemberOptions{
		UserID:      s.Bot.ID,
		AccessLevel: new(gitlab.DeveloperPermissions),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("add the bot to %s: %w", name, err)
	}
	_, _, err = s.Admin.Projects.AddProjectHook(project.ID, &gitlab.AddProjectHookOptions{
		URL:                      new(WebhookURL),
		Token:                    new(s.WebhookSecret),
		IssuesEvents:             new(true),
		ConfidentialIssuesEvents: new(true),
		NoteEvents:               new(true),
		ConfidentialNoteEvents:   new(true),
		MergeRequestsEvents:      new(true),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("add the webhook to %s: %w", name, err)
	}
	return project, nil
}
