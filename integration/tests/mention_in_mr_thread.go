package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testMentionInMRThread checks that the bot answers a mention in a thread on
// a merge request's diff in that same thread.
var testMentionInMRThread = Test{
	Name:        "MentionInMRThread",
	NeedsClaude: true,
	Run:         mentionInMRThread,
}

func mentionInMRThread(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("mr-thread")})
	if err != nil {
		return err
	}

	mr, err := s.CreateMergeRequest(ctx, project, "add-greeting", "greeting.py",
		"def greet(name):\n    return 'Hello, ' + name\n")
	if err != nil {
		return err
	}

	// GitLab computes the diff after it opens the merge request.
	var diff gitlab.MergeRequestDiffRefs
	hasDiff := func(ctx context.Context) bool {
		got, _, err := s.Admin.MergeRequests.GetMergeRequest(project.ID, mr.IID, nil, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}
		diff = got.DiffRefs
		return diff.HeadSha != ""
	}
	err = stack.WaitFor(ctx, "the merge request's diff", hasDiff)
	if err != nil {
		return err
	}

	thread, _, err := s.Admin.Discussions.CreateMergeRequestDiscussion(project.ID, mr.IID, &gitlab.CreateMergeRequestDiscussionOptions{
		Body: new(mention("What does this line do?")),
		Position: &gitlab.PositionOptions{
			PositionType: new("text"),
			BaseSHA:      new(diff.BaseSha),
			StartSHA:     new(diff.StartSha),
			HeadSHA:      new(diff.HeadSha),
			NewPath:      new("greeting.py"),
			NewLine:      new(int64(2)),
		},
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("start a thread on the diff: %w", err)
	}

	hasBotReply := func(ctx context.Context) bool {
		thread, _, err := s.Admin.Discussions.GetMergeRequestDiscussion(project.ID, mr.IID, thread.ID, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}
		for _, n := range thread.Notes {
			if n.Author.Username == stack.BotUsername {
				return true
			}
		}
		return false
	}
	return stack.WaitFor(ctx, "the bot to reply in the thread", hasBotReply)
}
