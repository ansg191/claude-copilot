package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeReconciler struct {
	project, group int64
	err            error
}

func (f *fakeReconciler) ReconcileProject(_ context.Context, id int64) error {
	f.project = id
	return f.err
}
func (f *fakeReconciler) ReconcileGroup(_ context.Context, id int64) error {
	f.group = id
	return f.err
}

func TestSystemHook(t *testing.T) {
	tests := []struct {
		name, token, body string
		project, group    int64
		fail              bool
		status            int
	}{
		{"project add", "sys", `{"event_name":"user_add_to_team","user_username":"claude","project_id":5}`, 5, 0, false, 202},
		{"project remove", "sys", `{"event_name":"user_remove_from_team","user_username":"claude","project_id":5}`, 5, 0, false, 202},
		{"project update", "sys", `{"event_name":"user_update_for_team","user_username":"claude","project_id":5}`, 5, 0, false, 202},
		{"project created", "sys", `{"event_name":"project_create","project_id":5}`, 5, 0, false, 202},
		{"group add", "sys", `{"event_name":"user_add_to_group","user_username":"claude","group_id":6}`, 0, 6, false, 202},
		{"group remove", "sys", `{"event_name":"user_remove_from_group","user_username":"claude","group_id":6}`, 0, 6, false, 202},
		{"group update", "sys", `{"event_name":"user_update_for_group","user_username":"claude","group_id":6}`, 0, 6, false, 202},
		{"other user", "sys", `{"event_name":"user_add_to_team","user_username":"alice","project_id":5}`, 0, 0, false, 202},
		{"invalid id", "sys", `{"event_name":"project_create","project_id":0}`, 0, 0, false, 202},
		{"malformed", "sys", `{`, 0, 0, false, 202},
		{"unauthorized", "bad", `{"event_name":"project_create","project_id":5}`, 0, 0, false, 401},
		{"api failure", "sys", `{"event_name":"project_create","project_id":5}`, 5, 0, true, 500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeReconciler{}
			if tt.fail {
				f.err = errors.New("unavailable")
			}
			r := httptest.NewRequest(http.MethodPost, "/system-hook", strings.NewReader(tt.body))
			r.Header.Set("X-Gitlab-Token", tt.token)
			w := httptest.NewRecorder()
			NewSystemHandler("sys", "claude", f).ServeHTTP(w, r)
			if w.Code != tt.status || f.project != tt.project || f.group != tt.group {
				t.Fatalf("status %d project %d group %d", w.Code, f.project, f.group)
			}
		})
	}
}
