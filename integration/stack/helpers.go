package stack

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
)

// CreateProject creates a project with a README, from opts (Name at least),
// makes the bot a Developer of it, and waits until the bot has added its
// webhook to the project.
func (s *Stack) CreateProject(ctx context.Context, opts *gitlab.CreateProjectOptions) (*gitlab.Project, error) {
	opts.InitializeWithReadme = new(true)

	project, _, err := s.Admin.Projects.CreateProject(opts, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("create project %s: %w", *opts.Name, err)
	}

	_, _, err = s.Admin.ProjectMembers.AddProjectMember(project.ID, &gitlab.AddProjectMemberOptions{
		UserID:      s.Bot.ID,
		AccessLevel: new(gitlab.DeveloperPermissions),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("add the bot to %s: %w", project.PathWithNamespace, err)
	}

	err = s.waitForAccess(ctx, project, s.Bot, gitlab.DeveloperPermissions)
	if err != nil {
		return nil, err
	}

	err = s.WaitForBotWebhook(ctx, project, true)
	if err != nil {
		return nil, err
	}

	return project, nil
}

// WaitForBotWebhook waits until project has the bot's webhook, if want is
// true, or no longer has it, if want is false.
func (s *Stack) WaitForBotWebhook(ctx context.Context, project *gitlab.Project, want bool) error {
	hasWebhook := func(ctx context.Context) bool {
		hooks, _, err := s.Admin.Projects.ListProjectHooks(project.ID, nil, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}

		found := slices.ContainsFunc(hooks, func(h *gitlab.ProjectHook) bool { return h.URL == ProjectHookURL })

		return found == want
	}

	what := "the bot to add its webhook to " + project.PathWithNamespace
	if !want {
		what = "the bot to remove its webhook from " + project.PathWithNamespace
	}

	return WaitFor(ctx, what, hasWebhook)
}

// CreateUser creates a user with a random password. An external user can
// see only the projects they are a member of.
func (s *Stack) CreateUser(ctx context.Context, username string, external bool) (*gitlab.User, error) {
	user, _, err := s.Admin.Users.CreateUser(&gitlab.CreateUserOptions{
		Username:            new(username),
		Name:                new(username),
		Email:               new(username + "@example.com"),
		ForceRandomPassword: new(true),
		SkipConfirmation:    new(true),
		External:            new(external),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("create user %s: %w", username, err)
	}

	return user, nil
}

// AddMember gives user the role level in project.
func (s *Stack) AddMember(ctx context.Context, project *gitlab.Project, user *gitlab.User, level gitlab.AccessLevelValue) error {
	_, _, err := s.Admin.ProjectMembers.AddProjectMember(project.ID, &gitlab.AddProjectMemberOptions{
		UserID:      user.ID,
		AccessLevel: new(level),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("add %s to %s: %w", user.Username, project.PathWithNamespace, err)
	}

	return s.waitForAccess(ctx, project, user, level)
}

// waitForAccess waits until GitLab gives user at least the role level in
// project. GitLab works out who can access what in the background after a
// membership changes, so for a few seconds, longer under load, it treats a
// new member as a stranger, both in access checks and in the project list
// the bot reads.
func (s *Stack) waitForAccess(ctx context.Context, project *gitlab.Project, user *gitlab.User, level gitlab.AccessLevelValue) error {
	hasAccess := func(ctx context.Context) bool {
		projects, _, err := s.Admin.Projects.ListProjects(&gitlab.ListProjectsOptions{
			Membership:     new(true),
			MinAccessLevel: new(level),
			Search:         new(project.Path),
		}, gitlab.WithSudo(user.ID), gitlab.WithContext(ctx))
		if err != nil {
			return false
		}

		for _, p := range projects {
			if p.ID == project.ID {
				return true
			}
		}

		return false
	}

	return WaitFor(ctx, fmt.Sprintf("%s's access to %s", user.Username, project.PathWithNamespace), hasAccess)
}

// CreateIssue creates an issue as root.
func (s *Stack) CreateIssue(ctx context.Context, project *gitlab.Project, title, description string) (*gitlab.Issue, error) {
	issue, _, err := s.Admin.Issues.CreateIssue(project.ID, &gitlab.CreateIssueOptions{
		Title:       new(title),
		Description: new(description),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("create issue in %s: %w", project.PathWithNamespace, err)
	}

	return issue, nil
}

// Comment comments body on an issue as author.
func (s *Stack) Comment(ctx context.Context, project *gitlab.Project, issueIID int64, author *gitlab.User, body string) (*gitlab.Note, error) {
	note, _, err := s.Admin.Notes.CreateIssueNote(project.ID, issueIID, &gitlab.CreateIssueNoteOptions{
		Body: new(body),
	}, gitlab.WithSudo(author.ID), gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("comment on issue %d as %s: %w", issueIID, author.Username, err)
	}

	return note, nil
}

// CommitFile commits a new file to branch, creating the branch from the
// default branch if it is another one.
func (s *Stack) CommitFile(ctx context.Context, project *gitlab.Project, branch, path, content string) error {
	opts := &gitlab.CreateCommitOptions{
		Branch:        new(branch),
		CommitMessage: new("Add " + path),
		Actions: []*gitlab.CommitActionOptions{{
			Action:   new(gitlab.FileCreate),
			FilePath: new(path),
			Content:  new(content),
		}},
	}
	if branch != project.DefaultBranch {
		opts.StartBranch = new(project.DefaultBranch)
	}

	_, _, err := s.Admin.Commits.CreateCommit(project.ID, opts, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("commit %s to %s: %w", path, branch, err)
	}

	return nil
}

// CreateMergeRequest commits a new file to a new branch and opens a merge
// request for it as root.
func (s *Stack) CreateMergeRequest(ctx context.Context, project *gitlab.Project, branch, path, content string) (*gitlab.MergeRequest, error) {
	err := s.CommitFile(ctx, project, branch, path, content)
	if err != nil {
		return nil, err
	}

	mr, _, err := s.Admin.MergeRequests.CreateMergeRequest(project.ID, &gitlab.CreateMergeRequestOptions{
		Title:        new("Add " + path),
		SourceBranch: new(branch),
		TargetBranch: new(project.DefaultBranch),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("open a merge request for %s: %w", branch, err)
	}

	return mr, nil
}

// CreateBotMergeRequest commits files (path to content) to a new branch and
// opens a merge request for it, all as the bot, assigned to assignee.
func (s *Stack) CreateBotMergeRequest(ctx context.Context, project *gitlab.Project, branch, description string, files map[string]string, assignee *gitlab.User) (*gitlab.MergeRequest, error) {
	opts := &gitlab.CreateCommitOptions{
		Branch:        new(branch),
		StartBranch:   new(project.DefaultBranch),
		CommitMessage: new("Add " + branch),
	}
	for path, content := range files {
		opts.Actions = append(opts.Actions, &gitlab.CommitActionOptions{
			Action:   new(gitlab.FileCreate),
			FilePath: new(path),
			Content:  new(content),
		})
	}

	asBot := gitlab.WithSudo(s.Bot.ID)

	_, _, err := s.Admin.Commits.CreateCommit(project.ID, opts, asBot, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("commit %s as the bot: %w", branch, err)
	}

	mr, _, err := s.Admin.MergeRequests.CreateMergeRequest(project.ID, &gitlab.CreateMergeRequestOptions{
		Title:        new("Add " + branch),
		Description:  new(description),
		SourceBranch: new(branch),
		TargetBranch: new(project.DefaultBranch),
		AssigneeID:   new(assignee.ID),
	}, asBot, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("open a merge request for %s as the bot: %w", branch, err)
	}

	return mr, nil
}

// FailPipeline marks the head commit of branch as failing a CI job named
// name, as an external CI system would, and returns the ID of the pipeline
// that fails. The test stack has no runner, so this is how its pipelines
// fail. GitLab makes a pipeline for the status (source "external"), and
// sends a pipeline webhook when it fails.
func (s *Stack) FailPipeline(ctx context.Context, project *gitlab.Project, branch, name, description string) (int64, error) {
	b, _, err := s.Admin.Branches.GetBranch(project.ID, branch, gitlab.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("get branch %s: %w", branch, err)
	}

	status, _, err := s.Admin.Commits.SetCommitStatus(project.ID, b.Commit.ID, &gitlab.SetCommitStatusOptions{
		State:       gitlab.Failed,
		Ref:         new(branch),
		Name:        new(name),
		Description: new(description),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("fail the pipeline of %s: %w", branch, err)
	}

	return status.PipelineID, nil
}

// CreateJobToken creates the token the bot gets for a job in project that
// asker started, and a GitLab client that uses it. canPush is false for a
// job on a merge request from a fork.
func (s *Stack) CreateJobToken(ctx context.Context, project *gitlab.Project, asker *gitlab.User, canPush bool) (gitlabadmin.Token, *gitlab.Client, error) {
	token, err := s.Orchestrator.CreateJobToken(ctx, "integration-"+project.Path, project.ID, asker.Username, canPush)
	if err != nil {
		return gitlabadmin.Token{}, nil, fmt.Errorf("create job token: %w", err)
	}

	client, err := gitlab.NewClient(token.Value, gitlab.WithBaseURL(gitlabURL+"/api/v4"))
	if err != nil {
		return gitlabadmin.Token{}, nil, err
	}

	return token, client, nil
}

// IsDenied reports whether err is GitLab refusing a request: 401, 403 or
// 404, which GitLab answers for projects the caller may not see.
func IsDenied(err error) bool {
	var resp *gitlab.ErrorResponse
	if !errors.As(err, &resp) {
		return false
	}
	// StatusCode, not Response.StatusCode: client-go returns 404s as the
	// shared gitlab.ErrNotFound, which has no Response.
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	}

	return false
}
