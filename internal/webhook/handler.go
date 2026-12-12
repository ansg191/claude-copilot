// Package webhook serves GitLab webhook deliveries.
package webhook

import (
	"crypto/subtle"
	"io"
	"net/http"

	gitlab "gitlab.com/gitlab-org/api/client-go"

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
}

// Handler is the http.Handler for GitLab webhooks. It authenticates the
// delivery, parses the event, and submits a message when the event addresses
// the bot.
type Handler struct {
	secret, botUsername string
	store               storage.Store
}

// NewHandler returns a Handler that checks deliveries against secret, detects
// mentions of botUsername, and submits messages to s.
func NewHandler(secret, botUsername string, s storage.Store) *Handler {
	return &Handler{secret: secret, botUsername: botUsername, store: s}
}

// ServeHTTP handles one webhook delivery. It rejects requests with a missing
// or wrong X-Gitlab-Token (always, if no secret is configured), ignores event
// kinds not in handledEvents, parses the rest with client-go's
// gitlab.ParseWebhook, and submits a message when trigger.DetectJob matches. Storage joins
// it to the target's active job or starts a new one. The message's dedup key
// is the webhook-id header, else Idempotency-Key, else "". It responds 202 on
// success.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get("X-Gitlab-Token")
	if h.secret == "" || subtle.ConstantTimeCompare([]byte(token), []byte(h.secret)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}

	kind := gitlab.HookEventType(r)
	if !handledEvents[kind] {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	event, err := gitlab.ParseWebhook(kind, body)
	if err != nil {
		http.Error(w, "parse event", http.StatusBadRequest)
		return
	}

	if j, m, ok := trigger.DetectJob(event, h.botUsername); ok {
		deliveryID := r.Header.Get("webhook-id")
		if deliveryID == "" {
			deliveryID = r.Header.Get("Idempotency-Key")
		}
		if _, err := h.store.SubmitMessage(r.Context(), j, m, deliveryID); err != nil {
			http.Error(w, "submit message", http.StatusInternalServerError)
			return
		}
	}

	w.WriteHeader(http.StatusAccepted)
}
