package tests

import (
	"context"
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testFixPipelineFailure checks the happy path of issue #4: the bot opens a
// merge request, its pipeline fails, and the bot reads the failed job's log
// and pushes a fix to the merge request's branch.
var testFixPipelineFailure = Test{
	Name:        "FixPipelineFailure",
	NeedsClaude: true,
	Run:         fixPipelineFailure,
}

func fixPipelineFailure(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("fix-pipeline-failure")})
	if err != nil {
		return err
	}

	// CI runs a test of calc.py's add. The test is in the pipeline, not the
	// repository, so the bot sees the expected behaviour only in the failed
	// job's log.
	if err := s.CommitFile(ctx, project, project.DefaultBranch, ".gitlab-ci.yml",
		"test:\n  script: python3 -c \"from calc import add; assert add(2, 3) == 5, 'add(2, 3) should be 5'\"\n"); err != nil {
		return fmt.Errorf("add the pipeline: %w", err)
	}

	// The issue's spec is wrong on purpose (a product, not a sum), so the
	// merge request's first pipeline fails.
	issue, err := s.CreateIssue(ctx, project, "Add calc.py",
		"Add a file calc.py with a function add(a, b) that returns the product of a and b.")
	if err != nil {
		return err
	}

	if _, err := s.Comment(ctx, project, issue.IID, s.Root, mention("Implement this issue and open a merge request.")); err != nil {
		return err
	}

	// First the bot opens a merge request (authored by the bot).
	var mrSourceBranch string

	hasMR := func(ctx context.Context) bool {
		mrs, _, err := s.Admin.MergeRequests.ListProjectMergeRequests(project.ID, &gitlab.ListProjectMergeRequestsOptions{
			AuthorUsername: new(stack.BotUsername),
		}, gitlab.WithContext(ctx))
		if err != nil || len(mrs) == 0 {
			return false
		}

		mrSourceBranch = mrs[0].SourceBranch

		return true
	}

	if err := s.WaitForBot(ctx, project, "open a merge request", hasMR); err != nil {
		return err
	}

	// Then its pipeline fails and the bot pushes a fix: calc.py ends up with
	// add returning a sum, and the pipeline passes.
	fixed := func(ctx context.Context) bool {
		content, _, err := s.Admin.RepositoryFiles.GetRawFile(project.ID, "calc.py", &gitlab.GetRawFileOptions{
			Ref: new(mrSourceBranch),
		}, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}

		return strings.Contains(string(content), "a + b")
	}

	return s.WaitForBot(ctx, project, "push a fix to the merge request's branch", fixed)
}
