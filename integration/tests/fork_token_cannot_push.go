package tests

import (
	"context"
	"errors"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testForkTokenCannotPush checks that the token of a job on a merge request
// from a fork cannot push to the job's project, by git or the API, so the
// fork's code never lands in a project branch. It can still comment.
var testForkTokenCannotPush = Test{
	Name: "ForkTokenCannotPush",
	Run:  forkTokenCannotPush,
}

func forkTokenCannotPush(ctx context.Context, s *stack.Stack) error {
	asker, err := s.CreateUser(ctx, "fork-token-asker", false)
	if err != nil {
		return err
	}

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("fork-token")})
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

	token, client, err := s.CreateJobToken(ctx, project, asker, false)
	if err != nil {
		return err
	}

	err = stack.PushNewBranch(ctx, stack.MakeCloneURL(project, token.Value), "bot-work")
	if err == nil {
		return errors.New("the fork job's token pushed a branch")
	}

	_, _, err = client.Commits.CreateCommit(project.ID, &gitlab.CreateCommitOptions{
		Branch:        new(project.DefaultBranch),
		CommitMessage: new("Delete README.md"),
		Actions: []*gitlab.CommitActionOptions{{
			Action:   new(gitlab.FileDelete),
			FilePath: new("README.md"),
		}},
	}, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want the fork job's API commit denied, got %v", err)
	}

	_, _, err = client.Notes.CreateIssueNote(project.ID, issue.IID, &gitlab.CreateIssueNoteOptions{
		Body: new("Done."),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("comment from the fork job: %w", err)
	}

	return nil
}
