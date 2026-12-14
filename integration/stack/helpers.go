package stack

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
	"github.com/ansg191/claude-copilot/internal/storage/postgres/sqlcdb"
)

// CreateProject creates a project with a README, from opts (Name at least),
// makes the bot a Developer of it, and adds a webhook that sends its issue,
// comment and merge request events to the bot.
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

	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, fmt.Errorf("generate webhook secret for %s: %w", project.PathWithNamespace, err)
	}
	secret, err := sqlcdb.New(s.DB).GetOrCreateProjectWebhookSecret(ctx, sqlcdb.GetOrCreateProjectWebhookSecretParams{
		ProjectID: project.ID,
		Secret:    "whsec_" + base64.StdEncoding.EncodeToString(random[:]),
	})
	if err != nil {
		return nil, fmt.Errorf("store webhook secret for %s: %w", project.PathWithNamespace, err)
	}

	_, _, err = s.Admin.Projects.AddProjectHook(project.ID, &gitlab.AddProjectHookOptions{
		URL:                      new(WebhookURL),
		SigningToken:             new(secret),
		IssuesEvents:             new(true),
		ConfidentialIssuesEvents: new(true),
		NoteEvents:               new(true),
		ConfidentialNoteEvents:   new(true),
		MergeRequestsEvents:      new(true),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("add the webhook to %s: %w", project.PathWithNamespace, err)
	}
	return project, nil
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
