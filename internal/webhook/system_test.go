package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const testSystemSecret = "system-s3cret"

// fakeReconciler records what it was asked to reconcile, as "project 5" or
// "group 9", and fails with err.
type fakeReconciler struct {
	calls []string
	err   error
}

func (f *fakeReconciler) ReconcileProject(ctx context.Context, projectID int64) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	f.calls = append(f.calls, fmt.Sprintf("project %d", projectID))

	return f.err
}

func (f *fakeReconciler) ReconcileGroup(ctx context.Context, groupID int64) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	f.calls = append(f.calls, fmt.Sprintf("group %d", groupID))

	return f.err
}

// teamEvent returns a system hook event about username's membership of
// project 5.
func teamEvent(eventName, username string) string {
	return `{"event_name":"` + eventName + `","user_username":"` + username + `","project_id":5,"access_level":"Developer"}`
}

// groupEvent returns a system hook event about username's membership of
// group 9.
func groupEvent(eventName, username string) string {
	return `{"event_name":"` + eventName + `","user_username":"` + username + `","group_id":9,"group_access":"Developer"}`
}

// projectEvent returns a system hook event about project 5.
func projectEvent(eventName string) string {
	return `{"event_name":"` + eventName + `","project_id":5,"path_with_namespace":"grp/proj"}`
}

func serveSystem(t *testing.T, secret, token, body string, reconciler *fakeReconciler) *httptest.ResponseRecorder {
	t.Helper()

	r := httptest.NewRequest(http.MethodPost, "/system-hook", strings.NewReader(body))
	r.Header.Set("X-Gitlab-Event", "System Hook")

	if token != "" {
		r.Header.Set("X-Gitlab-Token", token)
	}

	w := httptest.NewRecorder()
	NewSystemHandler(secret, testBot, reconciler).ServeHTTP(w, r)

	return w
}

func TestSystemHandler(t *testing.T) {
	tests := []struct {
		name       string
		secret     string
		token      string
		body       string
		wantStatus int
		wantCalls  []string
	}{
		{"missing token", testSystemSecret, "", teamEvent("user_add_to_team", testBot), 401, nil},
		{"wrong token", testSystemSecret, "nope", teamEvent("user_add_to_team", testBot), 401, nil},
		{"empty secret rejects any token", "", "anything", teamEvent("user_add_to_team", testBot), 401, nil},
		{"bot added to project", testSystemSecret, testSystemSecret, teamEvent("user_add_to_team", testBot), 202, []string{"project 5"}},
		{"bot removed from project", testSystemSecret, testSystemSecret, teamEvent("user_remove_from_team", testBot), 202, []string{"project 5"}},
		{"bot's project role changed", testSystemSecret, testSystemSecret, teamEvent("user_update_for_team", testBot), 202, []string{"project 5"}},
		{"someone else added to project", testSystemSecret, testSystemSecret, teamEvent("user_add_to_team", "alice"), 202, nil},
		{"bot added to group", testSystemSecret, testSystemSecret, groupEvent("user_add_to_group", testBot), 202, []string{"group 9"}},
		{"bot removed from group", testSystemSecret, testSystemSecret, groupEvent("user_remove_from_group", testBot), 202, []string{"group 9"}},
		{"someone else added to group", testSystemSecret, testSystemSecret, groupEvent("user_add_to_group", "alice"), 202, nil},
		{"project created", testSystemSecret, testSystemSecret, projectEvent("project_create"), 202, []string{"project 5"}},
		{"project moved", testSystemSecret, testSystemSecret, projectEvent("project_transfer"), 202, []string{"project 5"}},
		{"project deleted", testSystemSecret, testSystemSecret, projectEvent("project_destroy"), 202, []string{"project 5"}},
		{"project renamed", testSystemSecret, testSystemSecret, projectEvent("project_rename"), 202, nil},
		{"unknown event", testSystemSecret, testSystemSecret, `{"event_name":"something_new"}`, 202, nil},
		{"malformed body", testSystemSecret, testSystemSecret, "{not json", 202, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reconciler := &fakeReconciler{}

			w := serveSystem(t, tt.secret, tt.token, tt.body, reconciler)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}

			if !slices.Equal(reconciler.calls, tt.wantCalls) {
				t.Errorf("reconciled %q, want %q", reconciler.calls, tt.wantCalls)
			}
		})
	}
}

// TestSystemHandlerReconcileError checks that a failed reconcile gets 500.
func TestSystemHandlerReconcileError(t *testing.T) {
	reconciler := &fakeReconciler{err: errors.New("gitlab down")}

	w := serveSystem(t, testSystemSecret, testSystemSecret, teamEvent("user_add_to_team", testBot), reconciler)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

// TestSystemHandlerOutlivesRequest checks that projects are reconciled even
// when GitLab has stopped waiting for the response.
func TestSystemHandlerOutlivesRequest(t *testing.T) {
	for _, tc := range []struct {
		body string
		want string
	}{
		{teamEvent("user_add_to_team", testBot), "project 5"},
		{groupEvent("user_add_to_group", testBot), "group 9"},
		{projectEvent("project_create"), "project 5"},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/system-hook", strings.NewReader(tc.body))
		r.Header.Set("X-Gitlab-Token", testSystemSecret)

		reconciler := &fakeReconciler{}
		NewSystemHandler(testSystemSecret, testBot, reconciler).ServeHTTP(httptest.NewRecorder(), r)

		if want := []string{tc.want}; !slices.Equal(reconciler.calls, want) {
			t.Errorf("%s: reconciled %q, want %q", tc.body, reconciler.calls, want)
		}
	}
}
