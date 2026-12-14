package gitlabadmin

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// GetMergeRequest returns merge request iid of project projectID, as GitLab
// has it now.
func (c *Client) GetMergeRequest(ctx context.Context, projectID, iid int64) (*gitlab.MergeRequest, error) {
	mr, _, err := c.api.MergeRequests.GetMergeRequest(projectID, iid, nil, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: get merge request !%d of project %d: %w", iid, projectID, err)
	}

	return mr, nil
}

// ListBotMergeRequests lists the IIDs of the open merge requests in project
// projectID that the bot opened from branch sourceBranch.
func (c *Client) ListBotMergeRequests(ctx context.Context, projectID int64, sourceBranch string) ([]int64, error) {
	opts := &gitlab.ListProjectMergeRequestsOptions{
		PerPage:        100,
		State:          new("opened"),
		SourceBranch:   new(sourceBranch),
		AuthorUsername: new(c.botUsername),
	}

	mrs, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
		return c.api.MergeRequests.ListProjectMergeRequests(projectID, opts, page, gitlab.WithContext(ctx))
	})
	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: list the bot's merge requests from %q in project %d: %w", sourceBranch, projectID, err)
	}

	iids := make([]int64, 0, len(mrs))
	for _, mr := range mrs {
		iids = append(iids, mr.IID)
	}

	return iids, nil
}
