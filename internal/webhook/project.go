package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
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
	// ResolvePipelineMR returns the open merge request of the bot's that a
	// failed pipeline belongs to, checking the API, or an error if there is
	// none to fix. See gitlabadmin.Client.ResolvePipelineMR.
	ResolvePipelineMR(ctx context.Context, projectID int64, ev *gitlab.PipelineEvent) (*gitlabadmin.PipelineMR, error)
	// CommentOnMergeRequest posts body as a note of the bot on a merge
	// request. The handler uses it to hand a merge request back to a human
	// once a fix would go past the retry cap (gitlabadmin.MaxFixAttempts).
	CommentOnMergeRequest(ctx context.Context, projectID, iid int64, body string) error
}

// Store is where the project handler finds each project's signing token
// and puts the messages for the bot. *postgres.Store satisfies it.
type Store interface {
	// FindWebhookToken returns the signing token of projectID's webhook, or
	// storage.ErrNotFound if it has none.
	FindWebhookToken(ctx context.Context, projectID int64) (string, error)
	// SubmitMessage stores m for j; see storage.Store.
	SubmitMessage(ctx context.Context, j *job.Job, m *job.Message, deliveryID string) (storage.SubmitResult, error)
	// CountPipelineFixJobs returns how many fix jobs a merge request target
	// already has; see storage.Store.
	CountPipelineFixJobs(ctx context.Context, target job.Target) (int64, error)
}

// ProjectHandler is the http.Handler for the project webhooks that
// projecthooks.Reconciler adds. It checks the delivery's signature, parses
// the event, and submits a message when the event addresses the bot and its
// author may trigger it.
type ProjectHandler struct {
	botUsername string
	store       Store
	api         GitLabAPI
}

// NewProjectHandler returns a ProjectHandler that checks deliveries with the
// tokens in s, detects mentions of botUsername, asks api whether the author
// may trigger the bot and for the project's clone URL, and submits messages
// to s.
func NewProjectHandler(botUsername string, s Store, api GitLabAPI) *ProjectHandler {
	return &ProjectHandler{botUsername: botUsername, store: s, api: api}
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
//  6. If the event addresses the bot (trigger.DetectJob), GitLab decides
//     whether its author may trigger the bot in the project. If not, the
//     event is logged and ignored, without a reply.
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

	j, m, ok := trigger.DetectJob(event, h.botUsername)
	if !ok {
		log.Debug("webhook: ignored: event does not address the bot")
		w.WriteHeader(http.StatusAccepted)

		return
	}

	log = log.With("target", j.Target, "author", m.Author, "reason", m.Reason)
	log.Debug("webhook: event addresses the bot", "note_id", m.NoteID, "discussion_id", m.DiscussionID)

	// The signature vouches for the project in the body. The job must be
	// in that same project.
	if j.Target.ProjectID != projectID {
		log.Warn("webhook: ignored: event's target is in another project than the one it was signed for")
		w.WriteHeader(http.StatusAccepted)

		return
	}

	// A failed pipeline fixes the bot's own merge request: resolve the merge
	// request from the API (never trusting the event), enforce the retry
	// cap, and submit without the human-facing CanTrigger check — the author
	// is the bot itself.
	if m.Reason == job.ReasonPipelineFailed {
		h.handlePipeline(ctx, w, event.(*gitlab.PipelineEvent), &j, &m, deliveryID, log)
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

// handlePipeline handles a failed pipeline the bot ran (DetectJob already
// checked the status and the runner). It resolves the merge request from the
// API — the event's merge_request field for an MR pipeline, or the source
// branch for a branch pipeline — and starts a fix job only when the merge
// request is open, authored by the bot, at the pipeline's SHA, and not from
// a fork. The author is the bot itself, so there is no CanTrigger check.
// Past MaxFixAttempts fixes of one merge request, it comments asking a human
// to take over instead of queuing another job.
func (h *ProjectHandler) handlePipeline(ctx context.Context, w http.ResponseWriter, ev *gitlab.PipelineEvent, j *job.Job, m *job.Message, deliveryID string, log *slog.Logger) {
	mr, err := h.api.ResolvePipelineMR(ctx, j.Target.ProjectID, ev)
	if err != nil {
		log.Info("webhook: ignored: failed pipeline has no open merge request of the bot's to fix", "err", err)
		w.WriteHeader(http.StatusAccepted)

		return
	}

	// The API is the source of truth for everything the job needs.
	j.Target.IID = mr.IID
	j.ProjectPath = mr.ProjectPath
	j.Ref = fmt.Sprintf("refs/merge-requests/%d/head", mr.IID)
	j.SourceBranch = mr.SourceBranch
	j.TargetBranch = mr.TargetBranch

	fixes, err := h.store.CountPipelineFixJobs(ctx, j.Target)
	if err != nil {
		log.Error("webhook: count pipeline fix jobs", "err", err)
		http.Error(w, "count pipeline fix jobs", http.StatusInternalServerError)

		return
	}

	if fixes >= gitlabadmin.MaxFixAttempts {
		log.Info("webhook: fix attempts exhausted; asking a human to take over", "fixes", fixes)

		body := fmt.Sprintf("The pipeline on this merge request failed %d times and my automatic fixes did not get it to pass, so I am giving up on fixing it myself. A human needs to take over.", fixes)
		if err := h.api.CommentOnMergeRequest(ctx, j.Target.ProjectID, j.Target.IID, body); err != nil {
			log.Error("webhook: comment asking a human to take over", "err", err)
			http.Error(w, "comment on merge request", http.StatusInternalServerError)

			return
		}

		w.WriteHeader(http.StatusAccepted)

		return
	}

	j.CloneURL, err = h.api.GetCloneURL(ctx, j.Target.ProjectID)
	if err != nil {
		log.Error("webhook: get clone URL", "err", err)
		http.Error(w, "get clone URL", http.StatusInternalServerError)

		return
	}

	res, err := h.store.SubmitMessage(ctx, j, m, deliveryID)
	if err != nil {
		log.Error("webhook: submit message", "err", err)
		http.Error(w, "submit message", http.StatusInternalServerError)

		return
	}

	logSubmitResult(log, res)

	w.WriteHeader(http.StatusAccepted)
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
		log.Info("webhook: ignored: delivery already stored")
	case res.CreatedJob:
		log.Info("webhook: queued a new job", "job", res.JobID)
	default:
		log.Info("webhook: added a message to an active job", "job", res.JobID)
	}
}
