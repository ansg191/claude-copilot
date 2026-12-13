package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testEditedNoteDoesNotTrigger checks that editing a comment to add a mention
// of the bot starts no job: only new comments count.
var testEditedNoteDoesNotTrigger = Test{
	Name: "EditedNoteDoesNotTrigger",
	Run:  editedNoteDoesNotTrigger,
}

func editedNoteDoesNotTrigger(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("edited-note")})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	note, err := s.Comment(ctx, project, issue.IID, s.Root, "What is 2 + 2?")
	if err != nil {
		return err
	}

	err = s.WaitForWebhooks(ctx, project, "note_hooks", 1)
	if err != nil {
		return err
	}

	_, _, err = s.Admin.Notes.UpdateIssueNote(project.ID, issue.IID, note.ID, &gitlab.UpdateIssueNoteOptions{
		Body: new(mention("What is 2 + 2?")),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("edit the comment: %w", err)
	}

	return expectNoJobs(ctx, s, project, 2)
}
