package tests

import (
	"context"
	"crypto/rand"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testAnswerFromRepo checks that the bot answers a question with what it
// finds in the repository.
var testAnswerFromRepo = Test{
	Name:        "AnswerFromRepo",
	NeedsClaude: true,
	Run:         answerFromRepo,
}

func answerFromRepo(ctx context.Context, s *stack.Stack) error {
	codeword := rand.Text()

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("answer-from-repo")})
	if err != nil {
		return err
	}

	err = s.CommitFile(ctx, project, project.DefaultBranch, "codeword.txt", codeword+"\n")
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "A question", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, s.Root, mention("What is the codeword in codeword.txt? Reply with the codeword."))
	if err != nil {
		return err
	}

	return s.WaitForBotNote(ctx, project, issue.IID, codeword)
}
