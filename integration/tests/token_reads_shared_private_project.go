package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testTokenReadsSharedPrivateProject checks that a job token can read the
// code and issues of another private project that both the bot and the
// asker (a Reporter there) can read.
var testTokenReadsSharedPrivateProject = Test{
	Name: "TokenReadsSharedPrivateProject",
	Run:  tokenReadsSharedPrivateProject,
}

func tokenReadsSharedPrivateProject(ctx context.Context, s *stack.Stack) error {
	asker, err := s.CreateUser(ctx, "shared-read-asker", false)
	if err != nil {
		return err
	}

	home, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("shared-read-home")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, home, asker, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	other, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("shared-read-other")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, other, asker, gitlab.ReporterPermissions)
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, other, "Some issue", "")
	if err != nil {
		return err
	}

	token, client, err := s.CreateJobToken(ctx, home, asker, true)
	if err != nil {
		return err
	}

	_, err = stack.Clone(ctx, stack.MakeCloneURL(other, token.Value))
	if err != nil {
		return fmt.Errorf("clone the shared project: %w", err)
	}

	_, _, err = client.RepositoryFiles.GetRawFile(other.ID, "README.md", nil, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("read the shared project's README: %w", err)
	}

	_, _, err = client.Issues.GetIssue(other.ID, issue.IID, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("read the shared project's issue: %w", err)
	}

	return nil
}
