package tests

import (
	"context"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testGuestCannotTrigger checks that a Guest of the project who mentions the
// bot starts no job.
var testGuestCannotTrigger = Test{
	Name: "GuestCannotTrigger",
	Run:  guestCannotTrigger,
}

func guestCannotTrigger(ctx context.Context, s *stack.Stack) error {
	guest, err := s.CreateUser(ctx, "guest-trigger", false)
	if err != nil {
		return err
	}

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("guest-trigger")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, project, guest, gitlab.GuestPermissions)
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, guest, mention("What is 2 + 2?"))
	if err != nil {
		return err
	}

	return expectNoJobs(ctx, s, project, 1)
}
