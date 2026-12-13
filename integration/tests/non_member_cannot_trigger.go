package tests

import (
	"context"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testNonMemberCannotTrigger checks that someone who is not a member of a
// public project, but can comment on its issues, starts no job.
var testNonMemberCannotTrigger = Test{
	Name: "NonMemberCannotTrigger",
	Run:  nonMemberCannotTrigger,
}

func nonMemberCannotTrigger(ctx context.Context, s *stack.Stack) error {
	stranger, err := s.CreateUser(ctx, "non-member-trigger", false)
	if err != nil {
		return err
	}

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{
		Name:       new("non-member-trigger"),
		Visibility: new(gitlab.PublicVisibility),
	})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, stranger, mention("What is 2 + 2?"))
	if err != nil {
		return err
	}

	return expectNoJobs(ctx, s, project, 1)
}
