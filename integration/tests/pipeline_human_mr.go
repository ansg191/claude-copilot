package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testPipelineFailureOnHumanMR checks that a failed pipeline on a merge
// request a person opened does not start a job: the bot fixes only its own
// merge requests.
var testPipelineFailureOnHumanMR = Test{
	Name: "PipelineFailureOnHumanMR",
	Run:  pipelineFailureOnHumanMR,
}

func pipelineFailureOnHumanMR(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("pipeline-human-mr")})
	if err != nil {
		return err
	}

	// A failing pipeline: the test job exits 1.
	if err := s.CommitFile(ctx, project, project.DefaultBranch, ".gitlab-ci.yml",
		"test:\n  script: exit 1\n"); err != nil {
		return fmt.Errorf("add a failing pipeline: %w", err)
	}

	// A merge request of root's (a person), so its pipeline fails on a human's
	// MR. The merge request field of the pipeline event is set for MR pipelines.
	mr, err := s.CreateMergeRequest(ctx, project, "human-change", "change.txt", "change\n")
	if err != nil {
		return err
	}

	// Wait until the pipeline of the merge request's branch has failed, and
	// GitLab has sent the bot the pipeline webhooks.
	failed := func(ctx context.Context) bool {
		pipelines, _, err := s.Admin.Pipelines.ListProjectPipelines(project.ID, &gitlab.ListProjectPipelinesOptions{
			Ref: new(mr.SourceBranch),
		}, gitlab.WithContext(ctx))
		if err != nil || len(pipelines) == 0 {
			return false
		}

		return pipelines[0].Status == "failed"
	}

	if err := stack.WaitFor(ctx, "the pipeline to fail", failed); err != nil {
		return err
	}

	return expectNoPipelineJobs(ctx, s, project)
}

// expectNoPipelineJobs waits until GitLab has sent the bot a pipeline
// webhook for project, and fails if the project has any job.
func expectNoPipelineJobs(ctx context.Context, s *stack.Stack, project *gitlab.Project) error {
	err := s.WaitForWebhooks(ctx, project, "pipeline_hooks", 1)
	if err != nil {
		return err
	}

	jobs, err := s.ListJobs(ctx, project)
	if err != nil {
		return err
	}

	if len(jobs) > 0 {
		return fmt.Errorf("want no jobs, got %+v", jobs)
	}

	return nil
}
