package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/storage"
)

const (
	testSecret = "s3cret"
	testBot    = "claude"
)

type submitCall struct {
	job        job.Job
	msg        job.Message
	deliveryID string
}

// fakeStore records SubmitMessage calls. Other Store methods panic via the
// embedded nil interface; the handler must not call them.
type fakeStore struct {
	storage.Store
	calls []submitCall
	err   error
}

func (f *fakeStore) SubmitMessage(_ context.Context, j job.Job, m job.Message, deliveryID string) (storage.SubmitResult, error) {
	f.calls = append(f.calls, submitCall{j, m, deliveryID})
	return storage.SubmitResult{}, f.err
}

func notePayload(noteableType, author, note string) string {
	extra := `"issue":{"id":92,"iid":17}`
	if noteableType == "MergeRequest" {
		extra = `"merge_request":{"id":7,"iid":3,"source_branch":"feat","target_branch":"main"}`
	}
	return `{"object_kind":"note","event_type":"note","user":{"id":1,"username":"` + author + `"},` +
		`"project_id":5,"project":{"id":5,"path_with_namespace":"grp/proj","git_http_url":"http://example.com/grp/proj.git","default_branch":"main"},` +
		`"object_attributes":{"id":1244,"note":"` + note + `","noteable_type":"` + noteableType + `","discussion_id":"abc123"},` + extra + `}`
}

type request struct {
	token   string
	event   string
	body    string
	headers map[string]string
}

func serve(t *testing.T, secret string, store *fakeStore, rq request) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(rq.body))
	if rq.token != "" {
		r.Header.Set("X-Gitlab-Token", rq.token)
	}
	if rq.event != "" {
		r.Header.Set("X-Gitlab-Event", rq.event)
	}
	for k, v := range rq.headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	NewHandler(secret, testBot, store).ServeHTTP(w, r)
	return w
}

func TestServeHTTP(t *testing.T) {
	mention := notePayload("Issue", "alice", "@claude fix it")
	tests := []struct {
		name       string
		secret     string
		req        request
		storeErr   error
		wantStatus int
		wantCalls  int
	}{
		{"missing token", testSecret, request{event: "Note Hook", body: mention}, nil, 401, 0},
		{"wrong token", testSecret, request{token: "nope", event: "Note Hook", body: mention}, nil, 401, 0},
		{"empty secret rejects empty token", "", request{event: "Note Hook", body: mention}, nil, 401, 0},
		{"empty secret rejects any token", "", request{token: "anything", event: "Note Hook", body: mention}, nil, 401, 0},
		{"unhandled event kind", testSecret, request{token: testSecret, event: "Push Hook", body: "not even json"}, nil, 202, 0},
		{"missing event header", testSecret, request{token: testSecret, body: mention}, nil, 202, 0},
		{"malformed body", testSecret, request{token: testSecret, event: "Note Hook", body: "{not json"}, nil, 400, 0},
		{"matching note", testSecret, request{token: testSecret, event: "Note Hook", body: mention}, nil, 202, 1},
		{"matching confidential note", testSecret, request{token: testSecret, event: "Confidential Note Hook", body: mention}, nil, 202, 1},
		{"handled but non-matching", testSecret, request{token: testSecret, event: "Note Hook", body: notePayload("Issue", "alice", "no mention")}, nil, 202, 0},
		{"self-authored", testSecret, request{token: testSecret, event: "Note Hook", body: notePayload("Issue", "claude", "@claude hi")}, nil, 202, 0},
		{"store error", testSecret, request{token: testSecret, event: "Note Hook", body: mention}, errors.New("db down"), 500, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{err: tt.storeErr}
			w := serve(t, tt.secret, store, tt.req)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if len(store.calls) != tt.wantCalls {
				t.Errorf("SubmitMessage calls = %d, want %d", len(store.calls), tt.wantCalls)
			}
		})
	}
}

func TestServeHTTPSubmitsExpectedJobAndMessage(t *testing.T) {
	tests := []struct {
		name         string
		body         string
		headers      map[string]string
		wantJob      job.Job
		wantMsg      job.Message
		wantDelivery string
	}{
		{
			name:    "issue note, webhook-id",
			body:    notePayload("Issue", "alice", "@claude fix it"),
			headers: map[string]string{"webhook-id": "msg_1", "Idempotency-Key": "idem_1"},
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: "grp/proj", CloneURL: "http://example.com/grp/proj.git", Ref: "main",
			},
			wantMsg:      job.Message{Reason: job.ReasonMention, Author: "alice", Body: "fix it", NoteID: 1244, DiscussionID: "abc123"},
			wantDelivery: "msg_1",
		},
		{
			name:    "MR note, Idempotency-Key fallback",
			body:    notePayload("MergeRequest", "bob", "@claude review"),
			headers: map[string]string{"Idempotency-Key": "idem_2"},
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 3},
				ProjectPath: "grp/proj", CloneURL: "http://example.com/grp/proj.git", Ref: "refs/merge-requests/3/head",
				SourceBranch: "feat", TargetBranch: "main",
			},
			wantMsg:      job.Message{Reason: job.ReasonMention, Author: "bob", Body: "review", NoteID: 1244, DiscussionID: "abc123"},
			wantDelivery: "idem_2",
		},
		{
			name: "no delivery headers",
			body: notePayload("Issue", "alice", "@claude fix it"),
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: "grp/proj", CloneURL: "http://example.com/grp/proj.git", Ref: "main",
			},
			wantMsg:      job.Message{Reason: job.ReasonMention, Author: "alice", Body: "fix it", NoteID: 1244, DiscussionID: "abc123"},
			wantDelivery: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			w := serve(t, testSecret, store, request{token: testSecret, event: "Note Hook", body: tt.body, headers: tt.headers})
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", w.Code)
			}
			if len(store.calls) != 1 {
				t.Fatalf("SubmitMessage calls = %d, want 1", len(store.calls))
			}
			got := store.calls[0]
			if got.job != tt.wantJob {
				t.Errorf("job = %+v, want %+v", got.job, tt.wantJob)
			}
			if got.msg != tt.wantMsg {
				t.Errorf("message = %+v, want %+v", got.msg, tt.wantMsg)
			}
			if got.deliveryID != tt.wantDelivery {
				t.Errorf("deliveryID = %q, want %q", got.deliveryID, tt.wantDelivery)
			}
		})
	}
}
