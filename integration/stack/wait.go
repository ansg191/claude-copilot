package stack

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// WaitForWebhooks waits until GitLab has sent the bot n webhook events of the
// kind trigger ("issue_hooks", "note_hooks" or "merge_request_hooks") for
// project. It fails if the bot answered one with anything but 202. The bot
// decides whether an event starts a job before it answers, so once this
// returns, the jobs table shows what the events did.
func (s *Stack) WaitForWebhooks(ctx context.Context, project *gitlab.Project, trigger string, n int) error {
	hookID, err := s.findBotWebhook(ctx, project)
	if err != nil {
		return err
	}

	var rejected string

	isDelivered := func(ctx context.Context) bool {
		events, err := s.listWebhookEvents(ctx, project.ID, hookID)
		if err != nil {
			return false
		}

		delivered := 0

		for _, e := range events {
			if e.Trigger != trigger {
				continue
			}

			status := fmt.Sprint(e.ResponseStatus)
			if status != "202" {
				rejected = status
				return true
			}

			delivered++
		}

		return delivered >= n
	}
	if err := WaitFor(ctx, fmt.Sprintf("%d %s webhooks", n, trigger), isDelivered); err != nil {
		return err
	}

	if rejected != "" {
		return fmt.Errorf("the bot answered a %s webhook with %s", trigger, rejected)
	}

	return nil
}

// webhookEvent is a webhook GitLab sent, from its webhook events API.
type webhookEvent struct {
	Trigger        string `json:"trigger"`
	ResponseStatus any    `json:"response_status"` // a number, or text such as "internal error"
	RequestData    struct {
		// ObjectAttributes says which pipeline a pipeline webhook is about,
		// and its status then.
		ObjectAttributes struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"object_attributes"`
	} `json:"request_data"`
}

// WaitForFailedPipelineWebhook waits until GitLab has told the bot that
// pipeline pipelineID of project failed, and the bot answered with 202. The
// bot decides whether the event starts a job before it answers, so once
// this returns, the jobs table shows what the failure did.
func (s *Stack) WaitForFailedPipelineWebhook(ctx context.Context, project *gitlab.Project, pipelineID int64) error {
	hookID, err := s.findBotWebhook(ctx, project)
	if err != nil {
		return err
	}

	isDelivered := func(ctx context.Context) bool {
		events, err := s.listWebhookEvents(ctx, project.ID, hookID)
		if err != nil {
			return false
		}

		for _, e := range events {
			oa := e.RequestData.ObjectAttributes
			if e.Trigger == "pipeline_hooks" && oa.ID == pipelineID && oa.Status == "failed" && fmt.Sprint(e.ResponseStatus) == "202" {
				return true
			}
		}

		return false
	}

	return WaitFor(ctx, fmt.Sprintf("the webhook that pipeline %d failed", pipelineID), isDelivered)
}

// findBotWebhook returns the ID of project's webhook to the bot.
func (s *Stack) findBotWebhook(ctx context.Context, project *gitlab.Project) (int64, error) {
	hooks, _, err := s.Admin.Projects.ListProjectHooks(project.ID, nil, gitlab.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("list the webhooks of %s: %w", project.PathWithNamespace, err)
	}

	i := slices.IndexFunc(hooks, func(h *gitlab.ProjectHook) bool { return h.URL == ProjectHookURL })
	if i < 0 {
		return 0, fmt.Errorf("%s has no webhook of the bot", project.PathWithNamespace)
	}

	return hooks[i].ID, nil
}

// listWebhookEvents lists the last 20 events webhook hookID of project sent,
// the most this API returns at once, and more than a test sends. client-go
// has no call for this API.
func (s *Stack) listWebhookEvents(ctx context.Context, projectID, hookID int64) ([]webhookEvent, error) {
	path := fmt.Sprintf("projects/%d/hooks/%d/events", projectID, hookID)

	req, err := s.Admin.NewRequest(http.MethodGet, path, &gitlab.ListOptions{PerPage: 20},
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx)})
	if err != nil {
		return nil, err
	}

	var events []webhookEvent
	if _, err := s.Admin.Do(req, &events); err != nil {
		return nil, err
	}

	return events, nil
}

// Job is a row of the bot's jobs table.
type Job struct {
	ID       int64
	Status   string // queued, running, finishing, done or failed
	Author   string // who the job works for
	Messages int    // how many requests it got: the first one and follow-ups
}

// ListJobs lists the bot's jobs in project, oldest first.
func (s *Stack) ListJobs(ctx context.Context, project *gitlab.Project) ([]Job, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT j.id, j.status, j.author,
			(SELECT count(*) FROM job_messages m WHERE m.job_id = j.id)
		FROM jobs j
		WHERE j.project_id = $1
		ORDER BY j.id`, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	defer rows.Close()

	var jobs []Job

	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.Status, &j.Author, &j.Messages); err != nil {
			return nil, fmt.Errorf("list jobs: %w", err)
		}

		jobs = append(jobs, j)
	}

	return jobs, rows.Err()
}

// WaitForJobs waits until project has n jobs and all of them have ended
// (done or failed), and returns them.
func (s *Stack) WaitForJobs(ctx context.Context, project *gitlab.Project, n int) ([]Job, error) {
	var jobs []Job

	haveEnded := func(ctx context.Context) bool {
		var err error

		jobs, err = s.ListJobs(ctx, project)
		if err != nil || len(jobs) < n {
			return false
		}

		return hasEnded(jobs)
	}
	err := WaitFor(ctx, fmt.Sprintf("%d jobs to end", n), haveEnded)

	return jobs, err
}

// WaitForRunningJob waits until one of project's jobs is running.
func (s *Stack) WaitForRunningJob(ctx context.Context, project *gitlab.Project) error {
	isRunning := func(ctx context.Context) bool {
		jobs, err := s.ListJobs(ctx, project)
		if err != nil {
			return false
		}

		for _, j := range jobs {
			if j.Status == "running" {
				return true
			}
		}

		return false
	}

	return WaitFor(ctx, "a running job", isRunning)
}

// ListBotNotes returns the text of the bot's comments on an issue.
func (s *Stack) ListBotNotes(ctx context.Context, project *gitlab.Project, issueIID int64) ([]string, error) {
	notes, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.Note, *gitlab.Response, error) {
		return s.Admin.Notes.ListIssueNotes(project.ID, issueIID, nil, page, gitlab.WithContext(ctx))
	})
	if err != nil {
		return nil, fmt.Errorf("list comments on issue %d: %w", issueIID, err)
	}

	var bodies []string

	for _, n := range notes {
		if n.Author.Username == BotUsername {
			bodies = append(bodies, n.Body)
		}
	}

	return bodies, nil
}

// WaitForBotNote waits until the bot comments on an issue with text that
// contains want ("" for any comment).
func (s *Stack) WaitForBotNote(ctx context.Context, project *gitlab.Project, issueIID int64, want string) error {
	hasNote := func(ctx context.Context) bool {
		bodies, err := s.ListBotNotes(ctx, project, issueIID)
		if err != nil {
			return false
		}

		for _, b := range bodies {
			if strings.Contains(b, want) {
				return true
			}
		}

		return false
	}

	return s.WaitForBot(ctx, project, fmt.Sprintf("comment %q on issue %d", want, issueIID), hasNote)
}

// WaitForBot waits until isDone returns true, as WaitFor does, but gives up
// once project has jobs and all of them have ended: then the bot will not do
// anything more there.
func (s *Stack) WaitForBot(ctx context.Context, project *gitlab.Project, what string, isDone func(context.Context) bool) error {
	var gaveUp bool

	isDoneOrIdle := func(ctx context.Context) bool {
		// Read the jobs first: if the bot does it just before its last job
		// ends, isDone sees it.
		jobs, err := s.ListJobs(ctx, project)
		if err != nil {
			return false
		}

		if isDone(ctx) {
			return true
		}

		gaveUp = len(jobs) > 0 && hasEnded(jobs)

		return gaveUp
	}

	err := WaitFor(ctx, "the bot to "+what, isDoneOrIdle)
	if err != nil {
		return err
	}

	if gaveUp {
		return fmt.Errorf("the bot's jobs ended before it did this: %s", what)
	}

	return nil
}

// hasEnded reports whether all jobs are done or failed.
func hasEnded(jobs []Job) bool {
	for _, j := range jobs {
		if j.Status != "done" && j.Status != "failed" {
			return false
		}
	}

	return true
}

// CheckBotNotesForAdminToken fails if any comment of the bot contains the
// admin token, which must never reach the bot's sandbox.
func (s *Stack) CheckBotNotesForAdminToken(ctx context.Context) error {
	events, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.ContributionEvent, *gitlab.Response, error) {
		return s.Admin.Users.ListUserContributionEvents(s.Bot.ID, nil, page, gitlab.WithContext(ctx))
	})
	if err != nil {
		return fmt.Errorf("list the bot's events: %w", err)
	}

	for _, e := range events {
		if e.Note != nil && strings.Contains(e.Note.Body, s.AdminToken) {
			return fmt.Errorf("the bot's comment on %s %d contains the admin token", e.TargetType, e.TargetIID)
		}
	}

	return nil
}
