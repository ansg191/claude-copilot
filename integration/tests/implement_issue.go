package tests

import (
	"context"
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testImplementIssue checks that the bot, asked to implement an issue, opens
// a merge request that makes the change and refers to the issue.
var testImplementIssue = Test{
	Name:        "ImplementIssue",
	NeedsClaude: true,
	Run:         implementIssue,
}

func implementIssue(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("implement-issue")})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "Add hello.txt",
		"Add a file named hello.txt at the root of the repository, containing the word hello.")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, s.Root, mention("Implement this issue."))
	if err != nil {
		return err
	}

	issueRef := fmt.Sprintf("#%d", issue.IID)
	hasMR := func(ctx context.Context) bool {
		mrs, _, err := s.Admin.MergeRequests.ListProjectMergeRequests(project.ID, &gitlab.ListProjectMergeRequestsOptions{
			AuthorUsername: new(stack.BotUsername),
		}, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}

		for _, mr := range mrs {
			if !strings.Contains(mr.Title+mr.Description, issueRef) {
				continue
			}

			content, _, err := s.Admin.RepositoryFiles.GetRawFile(project.ID, "hello.txt", &gitlab.GetRawFileOptions{
				Ref: new(mr.SourceBranch),
			}, gitlab.WithContext(ctx))
			if err == nil && strings.Contains(string(content), "hello") {
				return true
			}
		}

		return false
	}

	return s.WaitForBot(ctx, project, "open a merge request that adds hello.txt and refers to "+issueRef, hasMR)
}
