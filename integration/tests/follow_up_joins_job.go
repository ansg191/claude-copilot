package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testFollowUpJoinsJob checks that a second request from the same person,
// sent while the bot works on their first, joins that job instead of
// starting another, and that the bot answers it.
var testFollowUpJoinsJob = Test{
	Name:        "FollowUpJoinsJob",
	NeedsClaude: true,
	Run:         followUpJoinsJob,
}

func followUpJoinsJob(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("follow-up")})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "Questions", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, s.Root, mention("Read README.md and tell me its first line."))
	if err != nil {
		return err
	}

	err = s.WaitForRunningJob(ctx, project)
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, s.Root, mention("Also, what is 3 + 3? Answer with the digit."))
	if err != nil {
		return err
	}

	jobs, err := s.WaitForJobs(ctx, project, 1)
	if err != nil {
		return err
	}

	if len(jobs) != 1 || jobs[0].Messages != 2 {
		return fmt.Errorf("want one job with both requests, got %+v", jobs)
	}

	return s.WaitForBotNote(ctx, project, issue.IID, "6")
}
