package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testAssignIssue checks that assigning an issue to the bot, with no comment,
// gets the bot working on it.
var testAssignIssue = Test{
	Name:        "AssignIssue",
	NeedsClaude: true,
	Run:         assignIssue,
}

func assignIssue(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("assign-issue")})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "Say hello",
		"Reply to this issue with a comment that says hello. Do not change any code.")
	if err != nil {
		return err
	}

	_, _, err = s.Admin.Issues.UpdateIssue(project.ID, issue.IID, &gitlab.UpdateIssueOptions{
		AssigneeID: new(s.Bot.ID),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("assign the issue to the bot: %w", err)
	}

	return s.WaitForBotNote(ctx, project, issue.IID, "")
}
