package tests

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testMentionInMRThread checks that the bot answers a mention in a thread on
// a line of a merge request's diff, in that thread and about that line. The
// file's lines each assign a different string, so only a bot that knows which
// line the thread is on can answer with the right one, and only it.
var testMentionInMRThread = Test{
	Name:        "MentionInMRThread",
	NeedsClaude: true,
	Run:         mentionInMRThread,
}

func mentionInMRThread(ctx context.Context, s *stack.Stack) error {
	values := []string{rand.Text(), rand.Text(), rand.Text()}
	asked := values[1] // the thread is on line 2

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("mr-thread")})
	if err != nil {
		return err
	}

	content := fmt.Sprintf("first = %q\nsecond = %q\nthird = %q\n", values[0], values[1], values[2])

	mr, err := s.CreateMergeRequest(ctx, project, "add-names", "names.py", content)
	if err != nil {
		return err
	}

	diff, err := waitForDiff(ctx, s, project, mr)
	if err != nil {
		return err
	}

	thread, _, err := s.Admin.Discussions.CreateMergeRequestDiscussion(project.ID, mr.IID, &gitlab.CreateMergeRequestDiscussionOptions{
		Body: new(mention("What string does this line assign? Reply with just the string.")),
		Position: &gitlab.PositionOptions{
			PositionType: new("text"),
			BaseSHA:      new(diff.BaseSha),
			StartSHA:     new(diff.StartSha),
			HeadSHA:      new(diff.HeadSha),
			NewPath:      new("names.py"),
			NewLine:      new(int64(2)),
		},
	}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("start a thread on the diff: %w", err)
	}

	hasAnswer := func(ctx context.Context) bool {
		replies, err := listThreadReplies(ctx, s, project, mr, thread.ID)
		return err == nil && strings.Contains(strings.Join(replies, "\n"), asked)
	}

	err = s.WaitForBot(ctx, project, "answer with the string on line 2 in the thread", hasAnswer)
	if err != nil {
		return err
	}

	replies, err := listThreadReplies(ctx, s, project, mr, thread.ID)
	if err != nil {
		return err
	}

	for _, v := range []string{values[0], values[2]} {
		if strings.Contains(strings.Join(replies, "\n"), v) {
			return fmt.Errorf("the bot answered about other lines too, so it did not know which line the thread is on: %q", replies)
		}
	}

	return nil
}

// waitForDiff waits until GitLab has computed mr's diff, which it does
// after it opens the merge request, and returns its refs.
func waitForDiff(ctx context.Context, s *stack.Stack, project *gitlab.Project, mr *gitlab.MergeRequest) (gitlab.MergeRequestDiffRefs, error) {
	var diff gitlab.MergeRequestDiffRefs

	hasDiff := func(ctx context.Context) bool {
		got, _, err := s.Admin.MergeRequests.GetMergeRequest(project.ID, mr.IID, nil, gitlab.WithContext(ctx))
		if err != nil {
			return false
		}

		diff = got.DiffRefs

		return diff.HeadSha != ""
	}

	err := stack.WaitFor(ctx, "the merge request's diff", hasDiff)

	return diff, err
}

// listThreadReplies returns the text of the bot's comments in the thread
// threadID on mr.
func listThreadReplies(ctx context.Context, s *stack.Stack, project *gitlab.Project, mr *gitlab.MergeRequest, threadID string) ([]string, error) {
	thread, _, err := s.Admin.Discussions.GetMergeRequestDiscussion(project.ID, mr.IID, threadID, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("get the thread: %w", err)
	}

	var replies []string

	for _, n := range thread.Notes {
		if n.Author.Username == stack.BotUsername {
			replies = append(replies, n.Body)
		}
	}

	return replies, nil
}
