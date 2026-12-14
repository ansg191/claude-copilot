package tests

import (
	"context"
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testFixFromReviewThread checks that the bot, asked on a merge request to
// fix something, pushes the fix to the merge request's branch.
var testFixFromReviewThread = Test{
	Name:        "FixFromReviewThread",
	NeedsClaude: true,
	Run:         fixFromReviewThread,
}

func fixFromReviewThread(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("fix-from-thread")})
	if err != nil {
		return err
	}

	mr, err := s.CreateMergeRequest(ctx, project, "add-greeting", "greeting.txt", "helo world\n")
	if err != nil {
		return err
	}

	_, _, err = s.Admin.Notes.CreateMergeRequestNote(project.ID, mr.IID, &gitlab.CreateMergeRequestNoteOptions{
		Body: new(mention("Fix the typo in greeting.txt on this merge request's branch.")),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("comment on the merge request: %w", err)
	}

	isFixed := func(ctx context.Context) bool {
		content, _, err := s.Admin.RepositoryFiles.GetRawFile(project.ID, "greeting.txt", &gitlab.GetRawFileOptions{
			Ref: new(mr.SourceBranch),
		}, gitlab.WithContext(ctx))

		return err == nil && strings.Contains(string(content), "hello world")
	}

	return s.WaitForBot(ctx, project, "push the fix to the merge request's branch", isFixed)
}
