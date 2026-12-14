package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/storage"
	"github.com/ansg191/claude-copilot/internal/trigger"
)

// handledEvents are the X-Gitlab-Event kinds that can address the bot. Other
// kinds are acknowledged and ignored without parsing.
var handledEvents = map[gitlab.EventType]bool{
	gitlab.EventTypeNote:          true,
	gitlab.EventConfidentialNote:  true,
	gitlab.EventTypeIssue:         true,
	gitlab.EventConfidentialIssue: true,
	gitlab.EventTypeMergeRequest:  true,
	gitlab.EventTypePipeline:      true,
}

// GitLabAPI is what the project handler asks GitLab. *gitlabadmin.Client
// satisfies it.
type GitLabAPI interface {
	// CanTrigger reports whether the user named username may trigger the bot
	// in project projectID.
	CanTrigger(ctx context.Context, projectID int64, username string) (bool, error)
	// GetCloneURL returns the HTTP clone URL of project projectID.
	GetCloneURL(ctx context.Context, projectID int64) (string, error)
	// GetMergeRequest returns merge request iid of project projectID.
	GetMergeRequest(ctx context.Context, projectID, iid int64) (*gitlab.MergeRequest, error)
	// ListBotMergeRequests lists the IIDs of the open merge requests in
	// project projectID that the bot opened from branch sourceBranch.
	ListBotMergeRequests(ctx context.Context, projectID int64, sourceBranch string) ([]int64, error)
}

// Store is where the project handler finds each project's signing token
// and puts the messages for the bot. *postgres.Store satisfies it.
type Store interface {
	// FindWebhookToken returns the signing token of projectID's webhook, or
	// storage.ErrNotFound if it has none.
	FindWebhookToken(ctx context.Context, projectID int64) (string, error)
	// SubmitMessage stores m for j; see storage.Store.
	SubmitMessage(ctx context.Context, j *job.Job, m *job.Message, deliveryID string) (storage.SubmitResult, error)
	// CountPipelineFixes returns how many pipeline failures were sent to
	// the bot on target since a person last addressed it there.
	CountPipelineFixes(ctx context.Context, target job.Target) (int, error)
}

// ProjectHandler is the http.Handler for the project webhooks that
// projecthooks.Reconciler adds. It checks the delivery's signature, parses
// the event, and submits a message when the event addresses the bot and its
// author may trigger it.
type ProjectHandler struct {
	botUsername string
	store       Store
	api         GitLabAPI
	// maxCIFixes is how many failed pipelines in a row the bot fixes on one
	// of its merge requests; 0 means none.
	maxCIFixes int
}

// NewProjectHandler returns a ProjectHandler that checks deliveries with the
// tokens in s, detects mentions of botUsername, asks api whether the author
// may trigger the bot and for the project's clone URL, and submits messages
// to s. On each merge request the bot opened, it sends the bot up to
// maxCIFixes failed pipelines in a row to fix.
func NewProjectHandler(botUsername string, s Store, api GitLabAPI, maxCIFixes int) *ProjectHandler {
	return &ProjectHandler{botUsername: botUsername, store: s, api: api, maxCIFixes: maxCIFixes}
}

// ServeHTTP handles one webhook delivery, in this order:
//
//  1. The body may be at most maxBodyBytes (else 413).
//  2. The body names the project it is from. That project's webhook must
//     have a signing token in the store (else 401).
//  3. The delivery's webhook-signature must be a signature, made with that
//     token, of its webhook-id, webhook-timestamp and body, and
//     webhook-timestamp must be within 5 minutes of now, so a recorded
//     delivery cannot be replayed later (else 401). GitLab signs
//     deliveries as the Standard Webhooks spec says.
//  4. Event kinds not in handledEvents are ignored.
//  5. The event is parsed. A body we cannot parse is logged and ignored.
//  6. If the event addresses the bot (trigger.DetectJob), or is a failed
//     pipeline the bot should fix (see detectPipelineFix), GitLab decides
//     whether its author may trigger the bot in the project. If not, the
//     event is logged and ignored, without a reply. A pipeline fix's author
//     is the merge request's assignee.
//  7. The job's clone URL comes from GitLab, not from the event.
//  8. The message goes to storage, which adds it to the active job of the
//     target and author or starts a new one. Its dedup key is the
//     webhook-id header.
//
// A delivery that passes steps 1-3 gets 202, ignored or not, unless the
// GitLab calls or storing its message fail (500).
func (h *ProjectHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deliveryID := r.Header.Get("webhook-id")
	kind := gitlab.HookEventType(r)
	ctx := logging.AddAttrs(r.Context(), "delivery_id", deliveryID, "event", kind)
	log := logging.Get(ctx)
	log.Debug("webhook: received", "remote_addr", r.RemoteAddr)

	body, ok := readBody(w, r, log)
	if !ok {
		return
	}

	projectID := readProjectID(body)
	ctx = logging.AddAttrs(ctx, "project", projectID)

	log = logging.Get(ctx)
	if !h.checkSignature(ctx, w, r, body, projectID) {
		return
	}

	if !handledEvents[kind] {
		log.Debug("webhook: ignored: event kind is not handled")
		w.WriteHeader(http.StatusAccepted)

		return
	}

	event, err := gitlab.ParseWebhook(kind, body)
	if err != nil {
		// Acknowledge: repeated 4xx responses can get GitLab to auto-disable
		// the hook, and a payload we can't parse is not the sender's fault
		// (e.g. a noteable_type value this client-go version doesn't know).
		log.Warn("webhook: ignored: parse event", "err", err, "body_bytes", len(body))
		w.WriteHeader(http.StatusAccepted)

		return
	}

	req, err := h.detectRequest(ctx, event)
	if errors.Is(err, errNotForBot) {
		log.Debug("webhook: ignored: event does not address the bot")
		w.WriteHeader(http.StatusAccepted)

		return
	}

	if err != nil {
		log.Error("webhook: look at the event", "err", err)
		http.Error(w, "look at the event", http.StatusInternalServerError)

		return
	}

	j, m := req.job, req.msg
	log = log.With("target", j.Target, "author", m.Author, "reason", m.Reason)
	log.Debug("webhook: event addresses the bot", "note_id", m.NoteID, "discussion_id", m.DiscussionID)

	// The signature vouches for the project in the body. The job must be
	// in that same project.
	if j.Target.ProjectID != projectID {
		log.Warn("webhook: ignored: event's target is in another project than the one it was signed for")
		w.WriteHeader(http.StatusAccepted)

		return
	}

	allowed, err := h.api.CanTrigger(ctx, j.Target.ProjectID, m.Author)
	if err != nil {
		log.Error("webhook: check author", "err", err)
		http.Error(w, "check author", http.StatusInternalServerError)

		return
	}

	if !allowed {
		log.Info("webhook: ignored: author may not trigger the bot")
		w.WriteHeader(http.StatusAccepted)

		return
	}

	// Git hands the job's token to the clone URL's host, so we ask GitLab
	// for the URL rather than trust the one in the event.
	j.CloneURL, err = h.api.GetCloneURL(ctx, j.Target.ProjectID)
	if err != nil {
		log.Error("webhook: get clone URL", "err", err)
		http.Error(w, "get clone URL", http.StatusInternalServerError)

		return
	}

	res, err := h.store.SubmitMessage(ctx, &j, &m, deliveryID)
	if err != nil {
		log.Error("webhook: submit message", "err", err)
		http.Error(w, "submit message", http.StatusInternalServerError)

		return
	}

	logSubmitResult(log, res)

	w.WriteHeader(http.StatusAccepted)
}

// errNotForBot means an event asks nothing of the bot.
var errNotForBot = errors.New("webhook: event does not address the bot")

// botRequest is what an event asks of the bot: the job and the message to
// submit.
type botRequest struct {
	job job.Job
	msg job.Message
}

// detectRequest returns what event asks of the bot, or errNotForBot.
func (h *ProjectHandler) detectRequest(ctx context.Context, event any) (botRequest, error) {
	if p, ok := trigger.DetectFailedPipeline(event); ok {
		return h.detectPipelineFix(ctx, p)
	}

	j, m, ok := trigger.DetectJob(event, h.botUsername)
	if !ok {
		return botRequest{}, errNotForBot
	}

	return botRequest{job: j, msg: m}, nil
}

// detectPipelineFix returns the request to fix failed pipeline p, or
// errNotForBot. The event does not say who opened the merge request, nor
// what its head is now, so GitLab is asked (trigger.DetectPipelineJob says
// what must hold). A branch pipeline's merge requests are the bot's open
// ones from that branch.
//
// After maxCIFixes fixes in a row on a merge request, failures are ignored
// until a person addresses the bot there. The last fix's prompt tells the
// bot to say so.
func (h *ProjectHandler) detectPipelineFix(ctx context.Context, p trigger.FailedPipeline) (botRequest, error) {
	log := logging.Get(ctx).With("pipeline", p.PipelineID)
	if h.maxCIFixes == 0 {
		log.Debug("webhook: ignored: fixing failed pipelines is turned off")
		return botRequest{}, errNotForBot
	}

	iids, err := h.listPipelineMergeRequests(ctx, p)
	if err != nil {
		return botRequest{}, err
	}

	for _, iid := range iids {
		mr, err := h.api.GetMergeRequest(ctx, p.ProjectID, iid)
		if err != nil {
			return botRequest{}, err
		}

		j, m, ok := trigger.DetectPipelineJob(p, mr, h.botUsername)
		if !ok {
			continue
		}

		req := botRequest{job: j, msg: m}
		if err := h.numberPipelineFix(ctx, &req); err != nil {
			return botRequest{}, err
		}

		return req, nil
	}

	log.Debug("webhook: ignored: pipeline is not on the head of a merge request the bot opened and someone is assigned")

	return botRequest{}, errNotForBot
}

// listPipelineMergeRequests lists the IIDs of the merge requests that
// pipeline p may be for: its merge request, or for a branch pipeline, the
// bot's open merge requests from that branch.
func (h *ProjectHandler) listPipelineMergeRequests(ctx context.Context, p trigger.FailedPipeline) ([]int64, error) {
	if p.MergeRequestIID != 0 {
		return []int64{p.MergeRequestIID}, nil
	}

	return h.api.ListBotMergeRequests(ctx, p.ProjectID, p.Ref)
}

// numberPipelineFix sets which fix in a row req asks for, or returns
// errNotForBot if the bot already made maxCIFixes fixes in a row on req's
// merge request.
func (h *ProjectHandler) numberPipelineFix(ctx context.Context, req *botRequest) error {
	n, err := h.store.CountPipelineFixes(ctx, req.job.Target)
	if err != nil {
		return err
	}

	p := req.msg.Pipeline
	if n >= h.maxCIFixes {
		logging.Get(ctx).Info("webhook: ignored: the bot already tried to fix this merge request's pipeline as often as it may",
			"target", req.job.Target, "pipeline", p.ID, "fixes", n)

		return errNotForBot
	}

	p.Attempt = n + 1
	p.MaxAttempts = h.maxCIFixes

	return nil
}

// checkSignature checks that the delivery was signed with the signing token
// of project projectID's webhook. If not, it writes the error response and
// returns false.
func (h *ProjectHandler) checkSignature(ctx context.Context, w http.ResponseWriter, r *http.Request, body []byte, projectID int64) bool {
	log := logging.Get(ctx)

	token, err := h.store.FindWebhookToken(ctx, projectID)
	if errors.Is(err, storage.ErrNotFound) {
		log.Warn("webhook: rejected: project has no webhook of ours", "remote_addr", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)

		return false
	}

	if err != nil {
		log.Error("webhook: find signing token", "err", err)
		http.Error(w, "find signing token", http.StatusInternalServerError)

		return false
	}

	verifier, err := standardwebhooks.NewWebhook(token)
	if err != nil {
		log.Error("webhook: read signing token", "err", err)
		http.Error(w, "read signing token", http.StatusInternalServerError)

		return false
	}

	if err := verifier.Verify(body, r.Header); err != nil {
		log.Warn("webhook: rejected: bad signature", "err", err, "remote_addr", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)

		return false
	}

	return true
}

// readProjectID returns the ID of the project an event says it is from, or
// 0 if it does not say. Every event the project webhooks send has it.
func readProjectID(body []byte) int64 {
	var event struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}

	_ = json.Unmarshal(body, &event) // on error, ID stays 0, which no project has

	return event.Project.ID
}

// logSubmitResult logs what storing a message did with it.
func logSubmitResult(log *slog.Logger, res storage.SubmitResult) {
	switch {
	case res.Duplicate:
		log.Info("webhook: ignored: delivery, or pipeline, already stored")
	case res.CreatedJob:
		log.Info("webhook: queued a new job", "job", res.JobID)
	default:
		log.Info("webhook: added a message to an active job", "job", res.JobID)
	}
}
