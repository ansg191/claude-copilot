package gitlabadmin

import (
	"context"
	"errors"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// MaxFixAttempts is how many jobs the bot may start to fix failing pipelines
// of one merge request. When one more failure would go past it, the webhook
// handler comments on the merge request asking a human to take over instead
// of queuing another job, so a fix that keeps failing CI stops looping.
const MaxFixAttempts = 3

// errNoBotMergeRequest is the one error callers must distinguish: there is
// no merge request of the bot's to fix (a human's merge request, or none).
var errNoBotMergeRequest = errors.New("no open merge request of the bot")

// PipelineMR is the merge request a failed pipeline belongs to, resolved
// from the API, so nothing about it is trusted from the webhook body. It is
// never from a fork: the bot never pushes to forks, so ResolvePipelineMR
// rejects them.
type PipelineMR struct {
	ProjectID    int64
	IID          int64
	ProjectPath  string // "group/project"
	SourceBranch string // the branch the job pushes its fix to
	TargetBranch string
	HeadSHA      string // the pipeline must have run on this commit
}

// ResolvePipelineMR returns the merge request that a failed pipeline event
// belongs to, or errNoBotMergeRequest when there is none of the bot's to
// fix. For an event whose merge_request field GitLab filled in (an MR
// pipeline) that is the merge request named there; for a branch pipeline it
// is the open one with source branch ref. The merge request must be open and
// authored by the bot, and the pipeline must have run on its current head: a
// failure on an older commit does not count.
func (c *Client) ResolvePipelineMR(ctx context.Context, projectID int64, ev *gitlab.PipelineEvent) (*PipelineMR, error) {
	oa := ev.ObjectAttributes

	var bm *gitlab.BasicMergeRequest

	if ev.MergeRequest.IID != 0 {
		mr, err := c.getMR(ctx, projectID, ev.MergeRequest.IID)
		if err != nil {
			return nil, err
		}

		bm = &mr.BasicMergeRequest
	} else {
		mr, err := c.findMRBySourceBranch(ctx, projectID, oa.Ref)
		if err != nil {
			return nil, err
		}

		bm = mr
	}

	if bm.Author == nil || bm.Author.Username != c.botUsername {
		return nil, errNoBotMergeRequest
	}

	if bm.SHA != oa.SHA {
		return nil, fmt.Errorf("gitlabadmin: pipeline ran on %s, but the merge request's head is %s", oa.SHA, bm.SHA)
	}

	// The bot never pushes to forks, so a fork's failing pipeline has no fix
	// to push.
	if bm.SourceProjectID != bm.TargetProjectID {
		return nil, errNoBotMergeRequest
	}

	return &PipelineMR{
		ProjectID:    projectID,
		IID:          bm.IID,
		ProjectPath:  ev.Project.PathWithNamespace,
		SourceBranch: bm.SourceBranch,
		TargetBranch: bm.TargetBranch,
		HeadSHA:      bm.SHA,
	}, nil
}

// getMR returns the open merge request iid of project projectID, or
// errNoBotMergeRequest.
func (c *Client) getMR(ctx context.Context, projectID, iid int64) (*gitlab.MergeRequest, error) {
	mr, _, err := c.api.MergeRequests.GetMergeRequest(projectID, iid, nil, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: get merge request %d of project %d: %w", iid, projectID, err)
	}

	if mr.State != "opened" {
		return nil, errNoBotMergeRequest
	}

	return mr, nil
}

// findMRBySourceBranch returns the open merge request of project projectID
// whose source branch is branch, or errNoBotMergeRequest. If several match
// (GitLab allows the same branch into several targets), the one updated
// last wins.
func (c *Client) findMRBySourceBranch(ctx context.Context, projectID int64, branch string) (*gitlab.BasicMergeRequest, error) {
	mrs, _, err := c.api.MergeRequests.ListProjectMergeRequests(projectID, &gitlab.ListProjectMergeRequestsOptions{
		SourceBranch: new(branch),
		State:        new("opened"),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: list merge requests of project %d from %q: %w", projectID, branch, err)
	}

	if len(mrs) == 0 {
		return nil, errNoBotMergeRequest
	}

	return mrs[0], nil
}

// CommentOnMergeRequest posts body as a note of the bot on the merge request
// iid of project projectID. The handler uses it when a fix would go past
// MaxFixAttempts, to hand the merge request back to a human.
func (c *Client) CommentOnMergeRequest(ctx context.Context, projectID, iid int64, body string) error {
	_, _, err := c.api.Notes.CreateMergeRequestNote(projectID, iid, &gitlab.CreateMergeRequestNoteOptions{
		Body: new(body),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("gitlabadmin: comment on merge request %d of project %d: %w", iid, projectID, err)
	}

	return nil
}
