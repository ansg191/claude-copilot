package gitlabadmin

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// GetCloneURL returns the HTTP clone URL of project projectID, as GitLab
// reports it.
func (c *Client) GetCloneURL(ctx context.Context, projectID int64) (string, error) {
	project, _, err := c.api.Projects.GetProject(projectID, nil, gitlab.WithContext(ctx))
	if err != nil {
		return "", fmt.Errorf("gitlabadmin: get project %d: %w", projectID, err)
	}

	if project.HTTPURLToRepo == "" {
		return "", fmt.Errorf("gitlabadmin: project %d has no HTTP clone URL", projectID)
	}

	return project.HTTPURLToRepo, nil
}
