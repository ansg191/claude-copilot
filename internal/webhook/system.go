package webhook

import (
	"context"
	"crypto/subtle"
	"net/http"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/logging"
)

// Reconciler adds and removes project webhooks. *projecthooks.Reconciler
// satisfies it.
type Reconciler interface {
	// ReconcileProject adds the webhook to project projectID if the bot is a
	// Developer or above there, and removes it otherwise.
	ReconcileProject(ctx context.Context, projectID int64) error
	// ReconcileGroup reconciles every project in group groupID and its
	// subgroups.
	ReconcileGroup(ctx context.Context, groupID int64) error
}

// GitLab stops waiting for a system hook's response after about 10
// seconds, which cancels the request's context. Reconciling goes on past
// that, until these timeouts, so a slow GitLab or database does not leave a
// project half done. GitLab does not send the event again.
const (
	projectReconcileTimeout = time.Minute
	groupReconcileTimeout   = 10 * time.Minute // a group can have many projects
)

// SystemHandler is the http.Handler for GitLab's system hook. When the bot
// joins or leaves a project or group, or a project is created, moved or
// deleted, it reconciles the webhooks of the projects concerned.
type SystemHandler struct {
	secret      string // the system hook's secret token, sent as X-Gitlab-Token
	botUsername string
	reconciler  Reconciler
}

// NewSystemHandler returns a SystemHandler that accepts deliveries whose
// X-Gitlab-Token is secret, and reconciles the projects of events about
// botUsername with reconciler.
func NewSystemHandler(secret, botUsername string, reconciler Reconciler) *SystemHandler {
	return &SystemHandler{secret: secret, botUsername: botUsername, reconciler: reconciler}
}

// ServeHTTP handles one system hook delivery:
//
//  1. Its X-Gitlab-Token must match the secret (else 401). With no secret,
//     every delivery is rejected.
//  2. The body may be at most maxBodyBytes (else 413).
//  3. Events that are not about the bot's projects are ignored.
//  4. The projects concerned are reconciled (500 if that fails).
//
// Every delivery that passes steps 1 and 2 gets 202, unless step 4 fails.
func (h *SystemHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := logging.AddAttrs(r.Context(), "event", gitlab.HookEventType(r))
	log := logging.Get(ctx)
	log.Debug("system hook: received", "remote_addr", r.RemoteAddr)

	if !h.isRightToken(r.Header.Get("X-Gitlab-Token")) {
		log.Warn("system hook: rejected: wrong or missing X-Gitlab-Token", "remote_addr", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)

		return
	}

	body, ok := readBody(w, r, log)
	if !ok {
		return
	}

	event, err := gitlab.ParseSystemhook(body)
	if err != nil {
		// Many event names are unknown to client-go; none of them matter.
		log.Debug("system hook: ignored: parse event", "err", err)
		w.WriteHeader(http.StatusAccepted)

		return
	}

	if err := h.reconcile(ctx, event); err != nil {
		log.Error("system hook: reconcile webhooks", "err", err)
		http.Error(w, "reconcile webhooks", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// reconcile reconciles the webhooks of the projects event is about, if it
// can change where the bot is a Developer.
func (h *SystemHandler) reconcile(ctx context.Context, event any) error {
	log := logging.Get(ctx)

	switch e := event.(type) {
	case *gitlab.UserTeamSystemEvent:
		// The bot joined or left a project, or its role there changed.
		if e.Username != h.botUsername {
			return nil
		}

		log.Info("system hook: bot's project membership changed", "event_name", e.EventName, "project", e.ProjectID)

		return h.reconcileProject(ctx, e.ProjectID)

	case *gitlab.UserGroupSystemEvent:
		// The bot joined or left a group, or its role there changed.
		if e.Username != h.botUsername {
			return nil
		}

		log.Info("system hook: bot's group membership changed", "event_name", e.EventName, "group", e.GroupID)

		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), groupReconcileTimeout)
		defer cancel()

		return h.reconciler.ReconcileGroup(ctx, e.GroupID)

	case *gitlab.ProjectSystemEvent:
		// A new project, or one moved into a group, may have the bot as a
		// group member. A deleted project's token can go.
		switch e.EventName {
		case "project_create", "project_transfer", "project_destroy":
			log.Info("system hook: project changed", "event_name", e.EventName, "project", e.ProjectID)
			return h.reconcileProject(ctx, e.ProjectID)
		}
	}

	return nil
}

// reconcileProject reconciles project projectID's webhook, going on after
// GitLab stops waiting for the response.
func (h *SystemHandler) reconcileProject(ctx context.Context, projectID int64) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), projectReconcileTimeout)
	defer cancel()

	return h.reconciler.ReconcileProject(ctx, projectID)
}

// isRightToken reports whether token, from X-Gitlab-Token, matches the
// secret. With no secret, no token is right.
func (h *SystemHandler) isRightToken(token string) bool {
	return h.secret != "" && subtle.ConstantTimeCompare([]byte(token), []byte(h.secret)) == 1
}
