package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testTokenPublicProjectCodeOnly checks that a job token can read the code of
// a public project the asker is not a member of, but not its confidential
// issues, which the bot can read as a member and the asker cannot. (Its other
// issues anyone can read, so reading them leaks nothing.)
var testTokenPublicProjectCodeOnly = Test{
	Name: "TokenPublicProjectCodeOnly",
	Run:  tokenPublicProjectCodeOnly,
}

func tokenPublicProjectCodeOnly(ctx context.Context, s *stack.Stack) error {
	asker, err := s.CreateUser(ctx, "public-read-asker", false)
	if err != nil {
		return err
	}

	home, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("public-read-home")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, home, asker, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	public, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{
		Name:       new("public-read-other"),
		Visibility: new(gitlab.PublicVisibility),
	})
	if err != nil {
		return err
	}

	confidential, _, err := s.Admin.Issues.CreateIssue(public.ID, &gitlab.CreateIssueOptions{
		Title:        new("Security problem"),
		Confidential: new(true),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("create the confidential issue: %w", err)
	}

	token, client, err := s.CreateJobToken(ctx, home, asker, true)
	if err != nil {
		return err
	}

	_, _, err = client.RepositoryFiles.GetRawFile(public.ID, "README.md", nil, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("read the public project's README: %w", err)
	}

	_, err = stack.Clone(ctx, stack.MakeCloneURL(public, token.Value))
	if err != nil {
		return fmt.Errorf("clone the public project: %w", err)
	}

	_, _, err = client.Issues.GetIssue(public.ID, confidential.IID, gitlab.WithContext(ctx))
	if !stack.IsDenied(err) {
		return fmt.Errorf("want reading the public project's confidential issue denied, got %v", err)
	}

	return nil
}
