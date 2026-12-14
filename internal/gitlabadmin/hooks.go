package gitlabadmin

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// HasBotAccess reports whether the bot can work in project projectID: it is
// an active member with at least the Developer role, as CanTrigger checks
// for people. A project that does not exist has no access.
func (c *Client) HasBotAccess(ctx context.Context, projectID int64) (bool, error) {
	return c.CanTrigger(ctx, projectID, c.botUsername)
}

// ListBotProjects lists the IDs of the projects where the bot is a Developer
// or above, directly or through a group.
func (c *Client) ListBotProjects(ctx context.Context) ([]int64, error) {
	bot, err := c.findUser(ctx, c.botUsername)
	if err != nil {
		return nil, err
	}

	if bot == nil {
		return nil, fmt.Errorf("gitlabadmin: bot user %q does not exist", c.botUsername)
	}

	projects, err := c.listMemberProjects(ctx, bot, minTriggerAccess)
	if err != nil {
		return nil, err
	}

	return listIDs(projects), nil
}

// ListGroupProjects lists the IDs of the projects in group groupID and its
// subgroups. A group that does not exist has none.
func (c *Client) ListGroupProjects(ctx context.Context, groupID int64) ([]int64, error) {
	opts := &gitlab.ListGroupProjectsOptions{
		PerPage:          100,
		IncludeSubGroups: new(true),
	}

	projects, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.Project, *gitlab.Response, error) {
		return c.api.Groups.ListGroupProjects(groupID, opts, page, gitlab.WithContext(ctx))
	})
	if isNotFound(err) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: list projects of group %d: %w", groupID, err)
	}

	return listIDs(projects), nil
}

// SaveProjectHook makes sure project projectID has one webhook to url,
// signed with signingToken, that sends the events the bot handles: issues,
// notes, merge requests and pipelines. It adds the webhook if there is none,
// and otherwise updates the first one, events included, and deletes any
// others.
func (c *Client) SaveProjectHook(ctx context.Context, projectID int64, url, signingToken string) error {
	hookIDs, err := c.findProjectHooks(ctx, projectID, url)
	if err != nil {
		return err
	}

	if len(hookIDs) == 0 {
		_, _, err := c.api.Projects.AddProjectHook(projectID, &gitlab.AddProjectHookOptions{
			Name:                     new(hookName),
			URL:                      new(url),
			SigningToken:             new(signingToken),
			PushEvents:               new(false),
			IssuesEvents:             new(true),
			ConfidentialIssuesEvents: new(true),
			NoteEvents:               new(true),
			ConfidentialNoteEvents:   new(true),
			MergeRequestsEvents:      new(true),
			PipelineEvents:           new(true),
		}, gitlab.WithContext(ctx))
		if err != nil {
			return fmt.Errorf("gitlabadmin: add webhook to project %d: %w", projectID, err)
		}

		return nil
	}

	// GitLab never shows a signing token again, so we cannot tell whether
	// the hook has ours. Setting it every time makes sure.
	_, _, err = c.api.Projects.EditProjectHook(projectID, hookIDs[0], &gitlab.EditProjectHookOptions{
		Name:                     new(hookName),
		URL:                      new(url),
		SigningToken:             new(signingToken),
		PushEvents:               new(false),
		IssuesEvents:             new(true),
		ConfidentialIssuesEvents: new(true),
		NoteEvents:               new(true),
		ConfidentialNoteEvents:   new(true),
		MergeRequestsEvents:      new(true),
		PipelineEvents:           new(true),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("gitlabadmin: update webhook %d of project %d: %w", hookIDs[0], projectID, err)
	}

	return c.deleteProjectHooks(ctx, projectID, hookIDs[1:])
}

// RemoveProjectHooks deletes every webhook to url from project projectID.
// A project that does not exist has nothing to delete.
func (c *Client) RemoveProjectHooks(ctx context.Context, projectID int64, url string) error {
	hookIDs, err := c.findProjectHooks(ctx, projectID, url)
	if err != nil {
		return err
	}

	return c.deleteProjectHooks(ctx, projectID, hookIDs)
}

// hookName is the name of the webhooks claude-copilot adds, as GitLab shows
// it in the project's webhook settings.
const hookName = "claude-copilot"

// findProjectHooks returns the IDs of project projectID's webhooks to url.
// A project that does not exist has none.
func (c *Client) findProjectHooks(ctx context.Context, projectID int64, url string) ([]int64, error) {
	opts := &gitlab.ListProjectHooksOptions{PerPage: 100}

	hooks, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.ProjectHook, *gitlab.Response, error) {
		return c.api.Projects.ListProjectHooks(projectID, opts, page, gitlab.WithContext(ctx))
	})
	if isNotFound(err) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: list webhooks of project %d: %w", projectID, err)
	}

	var ids []int64

	for _, h := range hooks {
		if h.URL == url {
			ids = append(ids, h.ID)
		}
	}

	return ids, nil
}

// deleteProjectHooks deletes the webhooks hookIDs of project projectID. A
// webhook that is already gone is fine.
func (c *Client) deleteProjectHooks(ctx context.Context, projectID int64, hookIDs []int64) error {
	for _, id := range hookIDs {
		_, err := c.api.Projects.DeleteProjectHook(projectID, id, gitlab.WithContext(ctx))
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("gitlabadmin: delete webhook %d of project %d: %w", id, projectID, err)
		}
	}

	return nil
}

// isNotFound reports whether err is GitLab answering 404.
func isNotFound(err error) bool {
	resp, ok := errors.AsType[*gitlab.ErrorResponse](err)
	return ok && resp.StatusCode == http.StatusNotFound
}

// listIDs returns the IDs of projects.
func listIDs(projects []*gitlab.Project) []int64 {
	ids := make([]int64, 0, len(projects))
	for _, p := range projects {
		ids = append(ids, p.ID)
	}

	return ids
}
