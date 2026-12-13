package tests

import (
	"context"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testReporterCannotTrigger checks that a Reporter of the project, one role
// below the Developer the bot requires, starts no job.
var testReporterCannotTrigger = Test{
	Name: "ReporterCannotTrigger",
	Run:  reporterCannotTrigger,
}

func reporterCannotTrigger(ctx context.Context, s *stack.Stack) error {
	reporter, err := s.CreateUser(ctx, "reporter-trigger", false)
	if err != nil {
		return err
	}

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("reporter-trigger")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, project, reporter, gitlab.ReporterPermissions)
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, reporter, mention("What is 2 + 2?"))
	if err != nil {
		return err
	}

	return expectNoJobs(ctx, s, project, 1)
}
