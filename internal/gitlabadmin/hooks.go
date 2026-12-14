package gitlabadmin

import (
	"context"
	"fmt"
	"sync"

	"github.com/ansg191/claude-copilot/internal/storage"
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// HookManager reconciles the hook at URL with the bot's effective project access.
type HookManager struct {
	mu      sync.Mutex
	client  *Client
	url     string
	secrets storage.ProjectWebhookSecretStore
}

func NewHookManager(client *Client, url string, secrets storage.ProjectWebhookSecretStore) *HookManager {
	return &HookManager{client: client, url: url, secrets: secrets}
}

func (m *HookManager) ReconcileProject(ctx context.Context, projectID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reconcileProject(ctx, projectID)
}

func (m *HookManager) reconcileProject(ctx context.Context, projectID int64) error {
	allowed, err := m.client.CanTrigger(ctx, projectID, m.client.botUsername)
	if err != nil {
		return err
	}

	var hooks []*gitlab.ProjectHook
	opts := &gitlab.ListProjectHooksOptions{ListOptions: gitlab.ListOptions{PerPage: 100}}
	for {
		page, resp, err := m.client.api.Projects.ListProjectHooks(projectID, opts, gitlab.WithContext(ctx))
		if err != nil {
			return fmt.Errorf("list hooks for project %d: %w", projectID, err)
		}
		hooks = append(hooks, page...)
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	var existing *gitlab.ProjectHook
	for _, hook := range hooks {
		if hook.URL == m.url {
			if allowed && existing == nil {
				existing = hook
				continue
			}
			if _, err := m.client.api.Projects.DeleteProjectHook(projectID, hook.ID, gitlab.WithContext(ctx)); err != nil {
				return fmt.Errorf("delete hook for project %d: %w", projectID, err)
			}
		}
	}

	if !allowed {
		return m.secrets.DeleteProjectWebhookSecret(ctx, projectID)
	}

	secret, err := m.secrets.GetOrCreateProjectWebhookSecret(ctx, projectID)
	if err != nil {
		return err
	}
	options := gitlab.AddProjectHookOptions{
		URL: &m.url, PushEvents: new(false), NoteEvents: new(true), ConfidentialNoteEvents: new(true),
		IssuesEvents: new(true), ConfidentialIssuesEvents: new(true), MergeRequestsEvents: new(true),
	}
	options.SigningToken = &secret

	if existing == nil {
		_, _, err = m.client.api.Projects.AddProjectHook(projectID, &options, gitlab.WithContext(ctx))
	} else {
		edit := gitlab.EditProjectHookOptions(options)
		edit.Token = new("")
		_, _, err = m.client.api.Projects.EditProjectHook(projectID, existing.ID, &edit, gitlab.WithContext(ctx))
	}
	if err != nil {
		return fmt.Errorf("configure hook for project %d: %w", projectID, err)
	}
	return nil
}

// ReconcileGroup includes subgroups and projects shared with the group.
func (m *HookManager) ReconcileGroup(ctx context.Context, groupID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	opts := &gitlab.ListGroupProjectsOptions{
		ListOptions: gitlab.ListOptions{PerPage: 100}, IncludeSubGroups: new(true), WithShared: new(true),
	}
	for {
		projects, resp, err := m.client.api.Groups.ListGroupProjects(groupID, opts, gitlab.WithContext(ctx))
		if err != nil {
			return fmt.Errorf("list projects for group %d: %w", groupID, err)
		}
		for _, project := range projects {
			if err := m.reconcileProject(ctx, project.ID); err != nil {
				return err
			}
		}
		if resp.NextPage == 0 {
			return nil
		}
		opts.Page = resp.NextPage
	}
}
