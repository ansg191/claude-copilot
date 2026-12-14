package tests

import (
	"context"
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testTokenWritesJobProject checks that a job token can do the bot's work in
// the job's project: push a branch, open a merge request and comment.
var testTokenWritesJobProject = Test{
	Name: "TokenWritesJobProject",
	Run:  tokenWritesJobProject,
}

func tokenWritesJobProject(ctx context.Context, s *stack.Stack) error {
	asker, err := s.CreateUser(ctx, "token-writes-asker", false)
	if err != nil {
		return err
	}

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("token-writes")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, project, asker, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "Some work", "")
	if err != nil {
		return err
	}

	token, client, err := s.CreateJobToken(ctx, project, asker, true)
	if err != nil {
		return err
	}

	err = stack.PushNewBranch(ctx, stack.MakeCloneURL(project, token.Value), "bot-work")
	if err != nil {
		return fmt.Errorf("push to the job's project: %w", err)
	}

	// GitLab takes in a push in the background, so at first it may say the
	// pushed branch does not exist.
	var mrErr error

	isOpened := func(ctx context.Context) bool {
		_, _, mrErr = client.MergeRequests.CreateMergeRequest(project.ID, &gitlab.CreateMergeRequestOptions{
			Title:        new("Bot work"),
			SourceBranch: new("bot-work"),
			TargetBranch: new(project.DefaultBranch),
		}, gitlab.WithContext(ctx))

		return mrErr == nil || !strings.Contains(mrErr.Error(), "does not exist")
	}

	err = stack.WaitFor(ctx, "GitLab to see the pushed branch", isOpened)
	if err != nil {
		return err
	}

	if mrErr != nil {
		return fmt.Errorf("open a merge request in the job's project: %w", mrErr)
	}

	_, _, err = client.Notes.CreateIssueNote(project.ID, issue.IID, &gitlab.CreateIssueNoteOptions{
		Body: new("Done."),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("comment in the job's project: %w", err)
	}

	return nil
}
