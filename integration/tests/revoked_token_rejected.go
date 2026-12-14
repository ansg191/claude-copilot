package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testRevokedTokenRejected checks that GitLab refuses a job token once the
// orchestrator revokes it.
var testRevokedTokenRejected = Test{
	Name: "RevokedTokenRejected",
	Run:  revokedTokenRejected,
}

func revokedTokenRejected(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("revoked-token")})
	if err != nil {
		return err
	}

	token, client, err := s.CreateJobToken(ctx, project, s.Root, true)
	if err != nil {
		return err
	}

	_, _, err = client.RepositoryFiles.GetRawFile(project.ID, "README.md", nil, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("read the README before revoking: %w", err)
	}

	err = s.Orchestrator.RevokeToken(ctx, token.ID)
	if err != nil {
		return fmt.Errorf("revoke the token: %w", err)
	}

	_, _, err = client.RepositoryFiles.GetRawFile(project.ID, "README.md", nil, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want the revoked token refused, got %v", err)
	}

	return nil
}
