package tests

import (
	"context"
	"fmt"
	"strconv"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testJobTokenRevoked checks that the bot revokes a job's token when the job
// ends.
var testJobTokenRevoked = Test{
	Name:        "JobTokenRevoked",
	NeedsClaude: true,
	Run:         jobTokenRevoked,
}

func jobTokenRevoked(ctx context.Context, s *stack.Stack) error {
	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("job-token-revoked")})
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

	jobs, err := s.WaitForJobs(ctx, project, 1)
	if err != nil {
		return err
	}

	tokens, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.PersonalAccessToken, *gitlab.Response, error) {
		return s.Admin.PersonalAccessTokens.ListPersonalAccessTokens(&gitlab.ListPersonalAccessTokensOptions{
			UserID: new(s.Bot.ID),
		}, page, gitlab.WithContext(ctx))
	})
	if err != nil {
		return fmt.Errorf("list the bot's tokens: %w", err)
	}

	name := "claude-copilot-job-" + strconv.FormatInt(jobs[0].ID, 10)
	for _, t := range tokens {
		if t.Name != name {
			continue
		}

		if t.Active {
			return fmt.Errorf("token %s is still active after its job ended", name)
		}

		return nil
	}

	return fmt.Errorf("the bot has no token named %s", name)
}
