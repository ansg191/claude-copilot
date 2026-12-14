package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testFailedPipelineOnPersonsMR checks that a failed pipeline on a merge
// request a person opened starts no job: the bot fixes only its own.
var testFailedPipelineOnPersonsMR = Test{
	Name: "FailedPipelineOnPersonsMR",
	Run:  failedPipelineOnPersonsMR,
}

func failedPipelineOnPersonsMR(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("pipeline-persons-mr")})
	if err != nil {
		return err
	}

	mr, err := s.CreateMergeRequest(ctx, project, "add-greeting", "greeting.txt", "helo world\n")
	if err != nil {
		return err
	}

	// Assigned, as the bot's own merge requests must be, so only who
	// opened it keeps the bot out.
	_, _, err = s.Admin.MergeRequests.UpdateMergeRequest(project.ID, mr.IID, &gitlab.UpdateMergeRequestOptions{
		AssigneeID: new(s.Root.ID),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("assign the merge request: %w", err)
	}

	pipelineID, err := s.FailPipeline(ctx, project, mr.SourceBranch, "check", "greeting.txt has a typo")
	if err != nil {
		return err
	}

	err = s.WaitForFailedPipelineWebhook(ctx, project, pipelineID)
	if err != nil {
		return err
	}

	jobs, err := s.ListJobs(ctx, project)
	if err != nil {
		return err
	}

	if len(jobs) > 0 {
		return fmt.Errorf("want no jobs, got %d: %+v", len(jobs), jobs)
	}

	return nil
}
