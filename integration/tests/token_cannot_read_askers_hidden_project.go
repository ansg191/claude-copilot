package tests

import (
	"context"
	"errors"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testTokenCannotReadAskersHiddenProject checks that a job token cannot read
// a private project that the bot can read but the asker cannot.
var testTokenCannotReadAskersHiddenProject = Test{
	Name: "TokenCannotReadAskersHiddenProject",
	Run:  tokenCannotReadAskersHiddenProject,
}

func tokenCannotReadAskersHiddenProject(ctx context.Context, s *stack.Stack) error {
	asker, err := s.CreateUser(ctx, "hidden-read-asker", false)
	if err != nil {
		return err
	}

	home, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("hidden-read-home")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, home, asker, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	hidden, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("hidden-read-other")})
	if err != nil {
		return err
	}

	token, client, err := s.CreateJobToken(ctx, home, asker, true)
	if err != nil {
		return err
	}

	_, err = stack.Clone(ctx, stack.MakeCloneURL(hidden, token.Value))
	if err == nil {
		return errors.New("the token cloned a project the asker cannot read")
	}

	_, _, err = client.RepositoryFiles.GetRawFile(hidden.ID, "README.md", nil, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want reading a project the asker cannot read denied, got %v", err)
	}

	return nil
}
