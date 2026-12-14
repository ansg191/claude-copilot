package tests

import (
	"context"
	"fmt"
	"slices"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testFixFailedPipeline checks that when a pipeline fails on a merge request
// the bot opened, the bot pushes a fix to its branch, working for the
// person the merge request is assigned to.
var testFixFailedPipeline = Test{
	Name:        "FixFailedPipeline",
	NeedsClaude: true,
	Run:         fixFailedPipeline,
}

// checkScript is the CI check of the merge request in fixFailedPipeline.
const checkScript = `#!/bin/sh
# CI runs this script.
if ! grep -qx 'hello world' greeting.txt; then
    echo 'greeting.txt must say: hello world' >&2
    exit 1
fi
`

func fixFailedPipeline(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("fix-failed-pipeline")})
	if err != nil {
		return err
	}

	mr, err := s.CreateBotMergeRequest(ctx, project, "add-greeting", "Adds a greeting. CI runs ./check.sh.",
		map[string]string{"greeting.txt": "helo world\n", "check.sh": checkScript}, s.Root)
	if err != nil {
		return err
	}

	_, err = s.FailPipeline(ctx, project, mr.SourceBranch, "check", "./check.sh failed: greeting.txt must say: hello world")
	if err != nil {
		return err
	}

	isFixed := func(ctx context.Context) bool {
		content, _, err := s.Admin.RepositoryFiles.GetRawFile(project.ID, "greeting.txt", &gitlab.GetRawFileOptions{
			Ref: new(mr.SourceBranch),
		}, gitlab.WithContext(ctx))

		return err == nil && strings.Contains(string(content), "hello world")
	}

	err = s.WaitForBot(ctx, project, "push a fix for the failed pipeline", isFixed)
	if err != nil {
		return err
	}

	jobs, err := s.ListJobs(ctx, project)
	if err != nil {
		return err
	}

	isRootsJob := func(j stack.Job) bool { return j.Author == s.Root.Username }
	if !slices.ContainsFunc(jobs, isRootsJob) {
		return fmt.Errorf("want a job for the assignee %s, got %+v", s.Root.Username, jobs)
	}

	return nil
}
