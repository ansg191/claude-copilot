package tests

import (
	"context"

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
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("reply-to-mention")})
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, s.Root, mention("What is 2 + 2?"))
	if err != nil {
		return err
	}

	return s.WaitForBotNote(ctx, project, issue.IID, "")
}
