package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testReplyToMention checks that the bot replies when root mentions it in a
// comment on an issue.
var testReplyToMention = Test{
	Name:        "ReplyToMention",
	NeedsClaude: true,
	Run:         replyToMention,
}

func replyToMention(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, "reply-to-mention")
	if err != nil {
		return err
	}

	issue, _, err := s.Admin.Issues.CreateIssue(project.ID, &gitlab.CreateIssueOptions{
		Title: new("A question"),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("create issue: %w", err)
	}

	_, _, err = s.Admin.Notes.CreateIssueNote(project.ID, issue.IID, &gitlab.CreateIssueNoteOptions{
		Body: new("@" + stack.BotUsername + " What is 2 + 2?"),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("comment on the issue: %w", err)
	}

	hasBotNote := func(ctx context.Context) bool {
		notes, _, err := s.Admin.Notes.ListIssueNotes(project.ID, issue.IID, nil, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}
		for _, n := range notes {
			if n.Author.Username == stack.BotUsername {
				return true
			}
		}
		return false
	}
	return stack.WaitFor(ctx, "the bot to comment on the issue", hasBotNote)
}
