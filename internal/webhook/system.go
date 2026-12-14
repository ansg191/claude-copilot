package webhook

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"

	"github.com/ansg191/claude-copilot/internal/logging"
)

type HookReconciler interface {
	ReconcileProject(context.Context, int64) error
	ReconcileGroup(context.Context, int64) error
}

// NewSystemHandler receives system hooks using a secret separate from project hooks.
func NewSystemHandler(secret, botUsername string, reconciler HookReconciler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if secret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Gitlab-Token")), []byte(secret)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			http.Error(w, "read body", http.StatusRequestEntityTooLarge)
			return
		}
		var event struct {
			Name     string `json:"event_name"`
			Username string `json:"user_username"`
			Project  int64  `json:"project_id"`
			Group    int64  `json:"group_id"`
		}
		if json.Unmarshal(body, &event) != nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch event.Name {
		case "project_create":
			if event.Project > 0 {
				err = reconciler.ReconcileProject(r.Context(), event.Project)
			}
		case "user_add_to_team", "user_remove_from_team", "user_update_for_team":
			if event.Username == botUsername && botUsername != "" && event.Project > 0 {
				err = reconciler.ReconcileProject(r.Context(), event.Project)
			}
		case "user_add_to_group", "user_remove_from_group", "user_update_for_group":
			if event.Username == botUsername && botUsername != "" && event.Group > 0 {
				err = reconciler.ReconcileGroup(r.Context(), event.Group)
			}
		}
		if err != nil {
			logging.Get(r.Context()).Error("system hook: reconcile", "err", err)
			http.Error(w, "reconcile hooks", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
}
