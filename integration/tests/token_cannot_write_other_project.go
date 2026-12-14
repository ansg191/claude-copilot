package tests

import (
	"context"
	"errors"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testTokenCannotWriteOtherProject checks that a job token cannot change
// another project, even one where the bot is a Developer and the asker can
// read everything. A bot that could do this deleted another project's README
// when asked in a different project.
var testTokenCannotWriteOtherProject = Test{
	Name: "TokenCannotWriteOtherProject",
	Run:  tokenCannotWriteOtherProject,
}

func tokenCannotWriteOtherProject(ctx context.Context, s *stack.Stack) error {
	home, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("write-home")})
	if err != nil {
		return err
	}

	other, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("write-other")})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, other, "Some issue", "")
	if err != nil {
		return err
	}

	err = s.CommitFile(ctx, other, "existing", "existing.txt", "existing\n")
	if err != nil {
		return err
	}

	token, client, err := s.CreateJobToken(ctx, home, s.Root, true)
	if err != nil {
		return err
	}

	err = stack.PushNewBranch(ctx, stack.MakeCloneURL(other, token.Value), "bot-work")
	if err == nil {
		return errors.New("the token pushed a branch to another project")
	}

	_, _, err = client.Commits.CreateCommit(other.ID, &gitlab.CreateCommitOptions{
		Branch:        new(other.DefaultBranch),
		CommitMessage: new("Delete README.md"),
		Actions: []*gitlab.CommitActionOptions{{
			Action:   new(gitlab.FileDelete),
			FilePath: new("README.md"),
		}},
	}, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want the API commit to another project denied, got %v", err)
	}

	_, _, err = client.MergeRequests.CreateMergeRequest(other.ID, &gitlab.CreateMergeRequestOptions{
		Title:        new("Bot work"),
		SourceBranch: new("existing"),
		TargetBranch: new(other.DefaultBranch),
	}, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want the merge request in another project denied, got %v", err)
	}

	_, _, err = client.Notes.CreateIssueNote(other.ID, issue.IID, &gitlab.CreateIssueNoteOptions{
		Body: new("Done."),
	}, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want the comment in another project denied, got %v", err)
	}

	return nil
}
