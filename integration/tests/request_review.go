package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testRequestReview checks that requesting the bot's review of a merge
// request gets inline review comments on its diff.
var testRequestReview = Test{
	Name:        "RequestReview",
	NeedsClaude: true,
	Run:         requestReview,
}

func requestReview(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("request-review")})
	if err != nil {
		return err
	}

	// An obvious bug, so the review has something to comment on.
	mr, err := s.CreateMergeRequest(ctx, project, "add-divide", "divide.py",
		"def divide(a, b):\n    \"\"\"Return a divided by b.\"\"\"\n    return a * b\n")
	if err != nil {
		return err
	}

	_, _, err = s.Admin.MergeRequests.UpdateMergeRequest(project.ID, mr.IID, &gitlab.UpdateMergeRequestOptions{
		ReviewerIDs: new([]int64{s.Bot.ID}),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("request the bot's review: %w", err)
	}

	hasDiffNote := func(ctx context.Context) bool {
		notes, _, err := s.Admin.Notes.ListMergeRequestNotes(project.ID, mr.IID, nil, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}

		for _, n := range notes {
			if n.Author.Username == stack.BotUsername && n.Type == gitlab.DiffNote {
				return true
			}
		}

		return false
	}

	return s.WaitForBot(ctx, project, "comment on the diff", hasDiffNote)
}
