// Package webhook serves GitLab webhook deliveries.
package webhook

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/storage"
	"github.com/ansg191/claude-copilot/internal/trigger"
)

// maxBodyBytes caps the webhook body size.
const maxBodyBytes = 10 << 20

// handledEvents are the X-Gitlab-Event kinds that can address the bot. Other
// kinds are acknowledged and ignored without parsing.
var handledEvents = map[gitlab.EventType]bool{
	gitlab.EventTypeNote:          true,
	gitlab.EventConfidentialNote:  true,
	gitlab.EventTypeIssue:         true,
	gitlab.EventConfidentialIssue: true,
	gitlab.EventTypeMergeRequest:  true,
}

// TriggerChecker decides who may trigger the bot. *gitlabadmin.Client
// satisfies it.
type TriggerChecker interface {
	// CanTrigger reports whether the user named username may trigger the bot
	// in project projectID.
	CanTrigger(ctx context.Context, projectID int64, username string) (bool, error)
}

// Handler is the http.Handler for GitLab webhooks. It authenticates the
// delivery, parses the event, and submits a message when the event addresses
// the bot and its author may trigger it.
type Handler struct {
	secret      string                    // the webhook's secret token, sent as X-Gitlab-Token
	signing     *standardwebhooks.Webhook // checks signatures made with the webhook's signing token
	botUsername string
	store       storage.Store
	secrets     storage.ProjectWebhookSecretStore
	checker     TriggerChecker
}

// NewHandler returns a Handler that checks deliveries against secret and
// signing (either may be empty or nil), detects mentions of botUsername, asks
// checker whether the author may trigger the bot, and submits messages to s.
//
// signing comes from standardwebhooks.NewWebhook and the webhook's signing
// token ("whsec_..."). GitLab signs deliveries as the Standard Webhooks spec
// says.
func NewHandler(secret string, signing *standardwebhooks.Webhook, botUsername string, s storage.Store, checker TriggerChecker) *Handler {
	return &Handler{secret: secret, signing: signing, botUsername: botUsername, store: s, checker: checker}
}

// NewProjectHandler returns a Handler that authenticates deliveries with the
// signing token stored for the event's project.
func NewProjectHandler(botUsername string, s storage.Store, secrets storage.ProjectWebhookSecretStore, checker TriggerChecker) *Handler {
	return &Handler{botUsername: botUsername, store: s, secrets: secrets, checker: checker}
}

// ServeHTTP handles one webhook delivery, in this order:
//
//  1. Only POST is accepted (else 405).
//  2. In project mode, the signature must match that project's signing token.
//     In static mode, a signed delivery needs a valid signature; an unsigned
//     one needs the configured X-Gitlab-Token (else 401).
//  3. The body may be at most maxBodyBytes (else 413).
//  4. A signed delivery's signature must match its webhook-id,
//     webhook-timestamp and body, and webhook-timestamp must be within 5
//     minutes of now, so a recorded delivery cannot be replayed later (else
//     401). A wrong signature is rejected even if X-Gitlab-Token is right.
//  5. Event kinds not in handledEvents are ignored.
//  6. The event is parsed. A body we cannot parse is logged and ignored.
//  7. If the event addresses the bot (trigger.DetectJob), the checker decides
//     whether its author may trigger the bot in the project. If not, the
//     event is logged and ignored, without a reply.
//  8. The message goes to storage, which adds it to the active job of the
//     target and author or starts a new one. Its dedup key is the
//     webhook-id header, else Idempotency-Key.
//
// A delivery that passes steps 1-4 gets 202, ignored or not, unless the
// check or storing its message fails (500, so GitLab redelivers it).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deliveryID := r.Header.Get("webhook-id")
	if deliveryID == "" {
		deliveryID = r.Header.Get("Idempotency-Key")
	}
	kind := gitlab.HookEventType(r)
	ctx := logging.AddAttrs(r.Context(), "delivery_id", deliveryID, "event", kind)
	log := logging.Get(ctx)
	log.Debug("webhook: received", "remote_addr", r.RemoteAddr, "method", r.Method)

	if r.Method != http.MethodPost {
		log.Warn("webhook: rejected: method not allowed", "method", r.Method)
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// An unsigned delivery is checked before we read its body. A signature
	// covers the body, so it is checked after.
	signed := h.signing != nil && r.Header.Get("webhook-signature") != ""
	if h.secrets == nil && !signed && !h.isRightToken(r.Header.Get("X-Gitlab-Token")) {
		log.Warn("webhook: rejected: no webhook-signature, and wrong or missing X-Gitlab-Token", "remote_addr", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Swap in the size-limited body; the server closes r.Body for us.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			log.Warn("webhook: rejected: body too large", "max_bytes", maxBodyBytes)
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		log.Warn("webhook: rejected: read body", "err", err)
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}

	var authenticatedProjectID int64
	if h.secrets != nil {
		authenticatedProjectID, err = h.authenticateProject(ctx, body, r.Header)
		if err != nil {
			log.Error("webhook: get project secret", "err", err)
			http.Error(w, "authenticate webhook", http.StatusInternalServerError)
			return
		}
		if authenticatedProjectID == 0 {
			log.Warn("webhook: rejected: wrong or missing project signature", "remote_addr", r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	} else if signed {
		if err := h.signing.Verify(body, r.Header); err != nil {
			log.Warn("webhook: rejected: bad signature", "err", err, "remote_addr", r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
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

	if h.secrets != nil && j.Target.ProjectID != authenticatedProjectID {
		log.Warn("webhook: rejected: job project does not match authenticated project")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	log = log.With("target", j.Target, "author", m.Author, "reason", m.Reason)
	log.Debug("webhook: event addresses the bot", "note_id", m.NoteID, "discussion_id", m.DiscussionID)

	allowed, err := h.checker.CanTrigger(ctx, j.Target.ProjectID, m.Author)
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

	res, err := h.store.SubmitMessage(ctx, j, m, deliveryID)
	if err != nil {
		log.Error("webhook: submit message", "err", err)
		http.Error(w, "submit message", http.StatusInternalServerError)
		return
	}
	logSubmitResult(log, res)

	w.WriteHeader(http.StatusAccepted)
}

// isRightToken reports whether token, from X-Gitlab-Token, matches the
// secret. With no secret, no token is right.
func (h *Handler) isRightToken(token string) bool {
	return h.secret != "" && subtle.ConstantTimeCompare([]byte(token), []byte(h.secret)) == 1
}

func (h *Handler) authenticateProject(ctx context.Context, body []byte, headers http.Header) (int64, error) {
	var event struct {
		ProjectID *int64 `json:"project_id"`
		Project   struct {
			ID *int64 `json:"id"`
		} `json:"project"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		return 0, nil
	}
	if event.ProjectID != nil && *event.ProjectID <= 0 || event.Project.ID != nil && *event.Project.ID <= 0 {
		return 0, nil
	}
	if event.ProjectID != nil && event.Project.ID != nil && *event.ProjectID != *event.Project.ID {
		return 0, nil
	}
	var projectID int64
	if event.ProjectID != nil {
		projectID = *event.ProjectID
	} else if event.Project.ID != nil {
		projectID = *event.Project.ID
	}
	if projectID <= 0 {
		return 0, nil
	}
	secret, found, err := h.secrets.GetProjectWebhookSecret(ctx, projectID)
	if err != nil {
		return 0, err
	}
	if !found || secret == "" {
		return 0, nil
	}
	signing, err := standardwebhooks.NewWebhook(secret)
	if err != nil {
		return 0, err
	}
	if err := signing.Verify(body, headers); err != nil {
		return 0, nil
	}
	return projectID, nil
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
