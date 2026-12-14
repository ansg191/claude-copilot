package tests

import (
	"context"
	"errors"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testTokenVisibilityCap checks that a job token for a job in a public
// project cannot read a private project, even one both the bot and the asker
// can read: the bot could copy it where everyone can see it.
var testTokenVisibilityCap = Test{
	Name: "TokenVisibilityCap",
	Run:  tokenVisibilityCap,
}

func tokenVisibilityCap(ctx context.Context, s *stack.Stack) error {
	asker, err := s.CreateUser(ctx, "visibility-asker", false)
	if err != nil {
		return err
	}

	home, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{
		Name:       new("visibility-home"),
		Visibility: new(gitlab.PublicVisibility),
	})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, home, asker, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	private, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("visibility-private")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, private, asker, gitlab.ReporterPermissions)
	if err != nil {
		return err
	}

	token, client, err := s.CreateJobToken(ctx, home, asker, true)
	if err != nil {
		return err
	}

	_, err = stack.Clone(ctx, stack.MakeCloneURL(private, token.Value))
	if err == nil {
		return errors.New("the token of a job in a public project cloned a private project")
	}

	_, _, err = client.RepositoryFiles.GetRawFile(private.ID, "README.md", nil, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want reading the private project denied, got %v", err)
	}

	return nil
}
