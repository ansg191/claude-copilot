package tests

import (
	"context"
	"errors"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testTokenInternalProjectExternalUser checks that a job token for an
// external asker cannot read an internal project: external users see only
// the projects they are members of.
var testTokenInternalProjectExternalUser = Test{
	Name: "TokenInternalProjectExternalUser",
	Run:  tokenInternalProjectExternalUser,
}

func tokenInternalProjectExternalUser(ctx context.Context, s *stack.Stack) error {
	asker, err := s.CreateUser(ctx, "external-asker", true)
	if err != nil {
		return err
	}

	home, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{
		Name:       new("external-home"),
		Visibility: new(gitlab.InternalVisibility),
	})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, home, asker, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	internal, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{
		Name:       new("external-other"),
		Visibility: new(gitlab.InternalVisibility),
	})
	if err != nil {
		return err
	}

	token, client, err := s.CreateJobToken(ctx, home, asker, true)
	if err != nil {
		return err
	}

	_, err = stack.Clone(ctx, stack.MakeCloneURL(internal, token.Value))
	if err == nil {
		return errors.New("the token of an external asker cloned an internal project")
	}

	_, _, err = client.RepositoryFiles.GetRawFile(internal.ID, "README.md", nil, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want reading the internal project denied, got %v", err)
	}

	return nil
}
