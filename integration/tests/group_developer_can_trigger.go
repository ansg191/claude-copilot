package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testGroupDeveloperCanTrigger checks that a Developer of the project's
// group, who is not a member of the project itself, starts a job.
var testGroupDeveloperCanTrigger = Test{
	Name: "GroupDeveloperCanTrigger",
	Run:  groupDeveloperCanTrigger,
}

func groupDeveloperCanTrigger(ctx context.Context, s *stack.Stack) error {
	developer, err := s.CreateUser(ctx, "group-developer", false)
	if err != nil {
		return err
	}

	group, _, err := s.Admin.Groups.CreateGroup(&gitlab.CreateGroupOptions{
		Name: new("group-trigger"),
		Path: new("group-trigger"),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("create group: %w", err)
	}

	_, _, err = s.Admin.GroupMembers.AddGroupMember(group.ID, &gitlab.AddGroupMemberOptions{
		UserID:      new(developer.ID),
		AccessLevel: new(gitlab.DeveloperPermissions),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("add %s to the group: %w", developer.Username, err)
	}

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{
		Name:        new("group-trigger"),
		NamespaceID: new(group.ID),
	})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, developer, mention("Reply with just OK."))
	if err != nil {
		return err
	}

	err = s.WaitForWebhooks(ctx, project, "note_hooks", 1)
	if err != nil {
		return err
	}

	jobs, err := s.ListJobs(ctx, project)
	if err != nil {
		return err
	}

	if len(jobs) != 1 || jobs[0].Author != developer.Username {
		return fmt.Errorf("want one job for %s, got %+v", developer.Username, jobs)
	}

	return nil
}
