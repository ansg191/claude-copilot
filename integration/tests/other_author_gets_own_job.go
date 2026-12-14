package tests

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/integration/stack"
)

// testOtherAuthorGetsOwnJob checks that a request from a second person, sent
// while the bot works for a first on the same issue, gets a job of its own,
// and that the two jobs never run at the same time.
var testOtherAuthorGetsOwnJob = Test{
	Name:        "OtherAuthorGetsOwnJob",
	NeedsClaude: true,
	Run:         otherAuthorGetsOwnJob,
}

func otherAuthorGetsOwnJob(ctx context.Context, s *stack.Stack) error {
	alice, err := s.CreateUser(ctx, "own-job-alice", false)
	if err != nil {
		return err
	}

	bob, err := s.CreateUser(ctx, "own-job-bob", false)
	if err != nil {
		return err
	}

	project, err := s.CreateProject(ctx, &gitlab.CreateProjectOptions{Name: new("own-job")})
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, project, alice, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	err = s.AddMember(ctx, project, bob, gitlab.DeveloperPermissions)
	if err != nil {
		return err
	}

	issue, err := s.CreateIssue(ctx, project, "Questions", "")
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, alice, mention("Read README.md and tell me its first line."))
	if err != nil {
		return err
	}

	err = s.WaitForRunningJob(ctx, project)
	if err != nil {
		return err
	}

	_, err = s.Comment(ctx, project, issue.IID, bob, mention("What is 3 + 3?"))
	if err != nil {
		return err
	}

	jobs, err := waitForJobsOneAtATime(ctx, s, project, 2)
	if err != nil {
		return err
	}

	if jobs[0].Author != alice.Username || jobs[1].Author != bob.Username {
		return fmt.Errorf("want a job for %s, then one for %s, got %+v", alice.Username, bob.Username, jobs)
	}

	return nil
}

// waitForJobsOneAtATime waits until project has n jobs and all have ended,
// and fails if two of them were seen running at the same time.
func waitForJobsOneAtATime(ctx context.Context, s *stack.Stack, project *gitlab.Project, n int) ([]stack.Job, error) {
	var (
		bothRan bool
		jobs    []stack.Job
	)

	haveEnded := func(ctx context.Context) bool {
		got, err := s.ListJobs(ctx, project)
		if err != nil {
			return false
		}

		jobs = got
		running, ended := 0, 0

		for _, j := range jobs {
			switch j.Status {
			case "running":
				running++
			case "done", "failed":
				ended++
			}
		}

		if running > 1 {
			bothRan = true
		}

		return len(jobs) == n && ended == n
	}

	err := stack.WaitFor(ctx, fmt.Sprintf("%d jobs to end", n), haveEnded)
	if err != nil {
		return nil, err
	}

	if bothRan {
		return nil, fmt.Errorf("two jobs ran on the same issue at once: %+v", jobs)
	}

	return jobs, nil
}
