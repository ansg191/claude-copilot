package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
	"github.com/ansg191/claude-copilot/internal/job"
	"github.com/ansg191/claude-copilot/internal/storage"
)

const testBot = "claude"

// testSigningToken is project 5's signing token, as GitLab makes them:
// "whsec_" and a base64 32-byte key.
const testSigningToken = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw6U7H8tL+y4o="

type submitCall struct {
	job        job.Job
	msg        job.Message
	deliveryID string
}

// fakeStore has a signing token for project 5 only, and records
// SubmitMessage calls.
type fakeStore struct {
	calls      []submitCall
	err        error // SubmitMessage's error
	tokenErr   error // FindWebhookToken's error
	fixJobs    int64 // CountPipelineFixJobs's count
	fixJobsErr error // CountPipelineFixJobs's error
}

func (f *fakeStore) FindWebhookToken(_ context.Context, projectID int64) (string, error) {
	if f.tokenErr != nil {
		return "", f.tokenErr
	}

	if projectID != 5 {
		return "", storage.ErrNotFound
	}

	return testSigningToken, nil
}

func (f *fakeStore) SubmitMessage(_ context.Context, j *job.Job, m *job.Message, deliveryID string) (storage.SubmitResult, error) {
	f.calls = append(f.calls, submitCall{*j, *m, deliveryID})
	return storage.SubmitResult{}, f.err
}

func (f *fakeStore) CountPipelineFixJobs(_ context.Context, _ job.Target) (int64, error) {
	return f.fixJobs, f.fixJobsErr
}

// fakeGitLab lets everyone trigger the bot except deniedAuthor, and fails
// for errorAuthor. It records the (project, author) pairs it was asked about.
// Every project's clone URL is testCloneURL, unless cloneErr is set. For
// pipeline events it resolves the merge request in pipelineMR (or fails with
// pipelineMRErr) and records comments.
type fakeGitLab struct {
	asked         []string
	cloneErr      error
	pipelineMR    *gitlabadmin.PipelineMR
	pipelineMRErr error
	comments      []string // bodies of CommentOnMergeRequest calls
}

const (
	deniedAuthor = "guest"
	errorAuthor  = "broken"
	// testCloneURL differs from the payloads' git_http_url, so tests can
	// tell which one the handler used.
	testCloneURL = "https://gitlab.example.com/grp/proj.git"
)

func (f *fakeGitLab) CanTrigger(_ context.Context, projectID int64, username string) (bool, error) {
	f.asked = append(f.asked, fmt.Sprintf("%d/%s", projectID, username))
	if username == errorAuthor {
		return false, errors.New("gitlab down")
	}

	return username != deniedAuthor, nil
}

func (f *fakeGitLab) GetCloneURL(_ context.Context, _ int64) (string, error) {
	if f.cloneErr != nil {
		return "", f.cloneErr
	}

	return testCloneURL, nil
}

func (f *fakeGitLab) ResolvePipelineMR(_ context.Context, _ int64, _ *gitlab.PipelineEvent) (*gitlabadmin.PipelineMR, error) {
	if f.pipelineMRErr != nil {
		return nil, f.pipelineMRErr
	}

	return f.pipelineMR, nil
}

func (f *fakeGitLab) CommentOnMergeRequest(_ context.Context, _, _ int64, body string) error {
	f.comments = append(f.comments, body)
	return nil
}

func notePayload(noteableType, author, note string) string {
	extra := `"issue":{"id":92,"iid":17}`
	if noteableType == "MergeRequest" {
		extra = `"merge_request":{"id":7,"iid":3,"source_project_id":5,"target_project_id":5,"source_branch":"feat","target_branch":"main"}`
	}

	return `{"object_kind":"note","event_type":"note","user":{"id":1,"username":"` + author + `"},` +
		`"project_id":5,"project":{"id":5,"path_with_namespace":"grp/proj","git_http_url":"http://example.com/grp/proj.git","default_branch":"main"},` +
		`"object_attributes":{"id":1244,"note":"` + note + `","action":"create","noteable_type":"` + noteableType + `","discussion_id":"abc123"},` + extra + `}`
}

const projectJSON = `{"id":5,"path_with_namespace":"grp/proj","git_http_url":"http://example.com/grp/proj.git","default_branch":"main"}`

func issuePayload(author string) string {
	return `{"object_kind":"issue","event_type":"issue","user":{"username":"` + author + `"},"project":` + projectJSON + `,` +
		`"object_attributes":{"iid":23,"action":"update"},` +
		`"changes":{"assignees":{"previous":[],"current":[{"username":"claude"}]}}}`
}

func mergeRequestPayload(author string) string {
	return `{"object_kind":"merge_request","event_type":"merge_request","user":{"username":"` + author + `"},"project":` + projectJSON + `,` +
		`"object_attributes":{"iid":42,"state":"opened","action":"update","source_project_id":5,"target_project_id":5,"source_branch":"feat","target_branch":"main"},` +
		`"changes":{"reviewers":{"previous":[],"current":[{"username":"claude"}]}}}`
}

// pipelinePayload is a failed pipeline the bot ran on merge request 3, with
// the pipeline id 77.
func pipelinePayload(author string) string {
	return `{"object_kind":"pipeline","project":` + projectJSON + `,` +
		`"user":{"username":"` + author + `"},` +
		`"object_attributes":{"id":77,"ref":"feat","sha":"abc123","status":"failed"},` +
		`"merge_request":{"iid":3,"state":"opened","source_project_id":5,"target_project_id":5,"source_branch":"feat","target_branch":"main"}}`
}

type request struct {
	event    string
	body     string
	unsigned bool              // send no signature headers
	headers  map[string]string // replace these headers
}

// serve sends rq to a ProjectHandler, signed with testSigningToken unless
// rq.unsigned.
func serve(t *testing.T, store *fakeStore, api *fakeGitLab, rq request) *httptest.ResponseRecorder {
	t.Helper()
	return serveReader(t, store, api, rq, strings.NewReader(rq.body))
}

func serveReader(t *testing.T, store *fakeStore, api *fakeGitLab, rq request, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()

	r := httptest.NewRequest(http.MethodPost, "/project-hook", body)
	if rq.event != "" {
		r.Header.Set("X-Gitlab-Event", rq.event)
	}

	if !rq.unsigned {
		for k, v := range signHeaders(t, testSigningToken, rq.body, time.Now()) {
			r.Header.Set(k, v)
		}
	}

	for k, v := range rq.headers {
		r.Header.Set(k, v)
	}

	w := httptest.NewRecorder()
	NewProjectHandler(testBot, store, api).ServeHTTP(w, r)

	return w
}

func TestServeHTTP(t *testing.T) {
	mention := notePayload("Issue", "alice", "@claude fix it")

	tests := []struct {
		name       string
		req        request
		storeErr   error
		tokenErr   error
		wantStatus int
		wantCalls  int
	}{
		{"unsigned", request{event: "Note Hook", body: mention, unsigned: true}, nil, nil, 401, 0},
		{"project without our webhook", request{event: "Note Hook", body: strings.ReplaceAll(mention, `"id":5`, `"id":6`)}, nil, nil, 401, 0},
		{"body names no project", request{event: "Note Hook", body: "{not json"}, nil, nil, 401, 0},
		{"find token error", request{event: "Note Hook", body: mention}, nil, errors.New("db down"), 500, 0},
		{"unhandled event kind", request{event: "Push Hook", body: `{"project":{"id":5}}`}, nil, nil, 202, 0},
		{"missing event header", request{body: mention}, nil, nil, 202, 0},
		{"unknown noteable type is acknowledged", request{event: "Note Hook", body: notePayload("Wiki", "alice", "@claude hi")}, nil, nil, 202, 0},
		{"issue hook", request{event: "Issue Hook", body: issuePayload("alice")}, nil, nil, 202, 1},
		{"confidential issue hook", request{event: "Confidential Issue Hook", body: issuePayload("alice")}, nil, nil, 202, 1},
		{"issue hook by bot", request{event: "Issue Hook", body: issuePayload("claude")}, nil, nil, 202, 0},
		{"merge request hook", request{event: "Merge Request Hook", body: mergeRequestPayload("alice")}, nil, nil, 202, 1},
		{"merge request hook by bot", request{event: "Merge Request Hook", body: mergeRequestPayload("claude")}, nil, nil, 202, 0},
		{"issue hook store error", request{event: "Issue Hook", body: issuePayload("alice")}, errors.New("db down"), nil, 500, 1},
		{"matching note", request{event: "Note Hook", body: mention}, nil, nil, 202, 1},
		{"matching confidential note", request{event: "Confidential Note Hook", body: mention}, nil, nil, 202, 1},
		{"target in another project", request{event: "Note Hook", body: strings.Replace(mention, `"project_id":5`, `"project_id":6`, 1)}, nil, nil, 202, 0},
		{"handled but non-matching", request{event: "Note Hook", body: notePayload("Issue", "alice", "no mention")}, nil, nil, 202, 0},
		{"self-authored", request{event: "Note Hook", body: notePayload("Issue", "claude", "@claude hi")}, nil, nil, 202, 0},
		{"store error", request{event: "Note Hook", body: mention}, errors.New("db down"), nil, 500, 1},
		{"author may not trigger", request{event: "Note Hook", body: notePayload("Issue", deniedAuthor, "@claude hi")}, nil, nil, 202, 0},
		{"assigner may not trigger", request{event: "Issue Hook", body: issuePayload(deniedAuthor)}, nil, nil, 202, 0},
		{"reviewer requester may not trigger", request{event: "Merge Request Hook", body: mergeRequestPayload(deniedAuthor)}, nil, nil, 202, 0},
		{"author check error", request{event: "Note Hook", body: notePayload("Issue", errorAuthor, "@claude hi")}, nil, nil, 500, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{err: tt.storeErr, tokenErr: tt.tokenErr}

			w := serve(t, store, &fakeGitLab{}, tt.req)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}

			if len(store.calls) != tt.wantCalls {
				t.Errorf("SubmitMessage calls = %d, want %d", len(store.calls), tt.wantCalls)
			}
		})
	}
}

// TestServeHTTPChecksAuthor checks that the handler asks about the event's
// author in the event's project, and only for events that address the bot.
func TestServeHTTPChecksAuthor(t *testing.T) {
	api := &fakeGitLab{}
	for _, body := range []string{
		notePayload("Issue", "alice", "@claude fix it"),
		notePayload("Issue", "alice", "no mention"),
	} {
		serve(t, &fakeStore{}, api, request{event: "Note Hook", body: body})
	}

	if want := []string{"5/alice"}; !slices.Equal(api.asked, want) {
		t.Errorf("api asked about %q, want %q", api.asked, want)
	}
}

// TestServeHTTPCloneURLError checks that when GitLab cannot give the clone
// URL, nothing is stored and GitLab is told to redeliver.
func TestServeHTTPCloneURLError(t *testing.T) {
	store := &fakeStore{}
	api := &fakeGitLab{cloneErr: errors.New("gitlab down")}

	w := serve(t, store, api, request{event: "Note Hook", body: notePayload("Issue", "alice", "@claude fix it")})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}

	if len(store.calls) != 0 {
		t.Errorf("SubmitMessage calls = %d, want 0", len(store.calls))
	}
}

func TestServeHTTPSubmitsExpectedJobAndMessage(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantJob job.Job
		wantMsg job.Message
	}{
		{
			name: "issue note",
			body: notePayload("Issue", "alice", "@claude fix it"),
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: "grp/proj", CloneURL: testCloneURL, Ref: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonMention, Author: "alice", Body: "@claude fix it", NoteID: 1244, DiscussionID: "abc123"},
		},
		{
			name: "MR note",
			body: notePayload("MergeRequest", "bob", "@claude review"),
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 3},
				ProjectPath: "grp/proj", CloneURL: testCloneURL, Ref: "refs/merge-requests/3/head",
				SourceBranch: "feat", TargetBranch: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonMention, Author: "bob", Body: "@claude review", NoteID: 1244, DiscussionID: "abc123"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}

			w := serve(t, store, &fakeGitLab{}, request{event: "Note Hook", body: tt.body})
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", w.Code)
			}

			if len(store.calls) != 1 {
				t.Fatalf("SubmitMessage calls = %d, want 1", len(store.calls))
			}

			checkSubmitCall(t, &store.calls[0], &tt.wantJob, &tt.wantMsg)
		})
	}
}

// checkSubmitCall checks one SubmitMessage call against the job and message
// it should carry.
func checkSubmitCall(t *testing.T, got *submitCall, wantJob *job.Job, wantMsg *job.Message) {
	t.Helper()

	if got.job != *wantJob {
		t.Errorf("job = %+v, want %+v", got.job, *wantJob)
	}

	if got.msg != *wantMsg {
		t.Errorf("message = %+v, want %+v", got.msg, *wantMsg)
	}
	// The delivery ID is webhook-id, which signHeaders sets.
	if got.deliveryID != "msg_1" {
		t.Errorf("deliveryID = %q, want %q", got.deliveryID, "msg_1")
	}
}

func TestServeHTTPRejectsOversizedBody(t *testing.T) {
	store := &fakeStore{}
	body := strings.NewReader(strings.Repeat("a", maxBodyBytes+1))

	w := serveReader(t, store, &fakeGitLab{}, request{event: "Note Hook", unsigned: true}, body)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}

	if len(store.calls) != 0 {
		t.Errorf("SubmitMessage calls = %d, want 0", len(store.calls))
	}
}

func TestServeHTTPSubmitsIssueAndMergeRequestHooks(t *testing.T) {
	store := &fakeStore{}
	serve(t, store, &fakeGitLab{}, request{event: "Issue Hook", body: issuePayload("alice")})
	serve(t, store, &fakeGitLab{}, request{event: "Merge Request Hook", body: mergeRequestPayload("alice")})

	if len(store.calls) != 2 {
		t.Fatalf("SubmitMessage calls = %d, want 2", len(store.calls))
	}

	if got := store.calls[0]; got.msg.Reason != job.ReasonAssigned || got.job.Target != (job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 23}) {
		t.Errorf("issue call = %+v", got)
	}

	if got := store.calls[1]; got.msg.Reason != job.ReasonReviewRequested || got.job.Target != (job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 42}) {
		t.Errorf("merge request call = %+v", got)
	}
}

// testPipelineMR is the merge request the fake GitLab resolves a failed
// pipeline to.
var testPipelineMR = &gitlabadmin.PipelineMR{
	ProjectID: 5, IID: 3, ProjectPath: "grp/proj",
	SourceBranch: "feat", TargetBranch: "main", HeadSHA: "abc123",
}

func TestServeHTTPPipelineFailed(t *testing.T) {
	store := &fakeStore{}

	w := serve(t, store, &fakeGitLab{pipelineMR: testPipelineMR}, request{event: "Pipeline Hook", body: pipelinePayload("claude")})
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}

	if len(store.calls) != 1 {
		t.Fatalf("SubmitMessage calls = %d, want 1", len(store.calls))
	}

	wantJob := job.Job{
		Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 3},
		ProjectPath: "grp/proj", CloneURL: testCloneURL, Ref: "refs/merge-requests/3/head",
		SourceBranch: "feat", TargetBranch: "main",
	}
	wantMsg := job.Message{Reason: job.ReasonPipelineFailed, Author: "claude", PipelineID: 77}
	checkSubmitCall(t, &store.calls[0], &wantJob, &wantMsg)
}

func TestServeHTTPPipelineNoBotMR(t *testing.T) {
	store := &fakeStore{}
	api := &fakeGitLab{pipelineMRErr: errors.New("no open merge request of the bot")}

	w := serve(t, store, api, request{event: "Pipeline Hook", body: pipelinePayload("claude")})
	if w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want 202", w.Code)
	}

	if len(store.calls) != 0 {
		t.Errorf("SubmitMessage calls = %d, want 0", len(store.calls))
	}
}

func TestServeHTTPPipelineHumanAuthor(t *testing.T) {
	store := &fakeStore{}

	// A pipeline someone else ran is not the bot's to fix, whatever the merge
	// request is; it must not even be resolved.
	api := &fakeGitLab{pipelineMRErr: errors.New("must not be called")}

	w := serve(t, store, api, request{event: "Pipeline Hook", body: pipelinePayload("alice")})
	if w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want 202", w.Code)
	}

	if len(store.calls) != 0 {
		t.Errorf("SubmitMessage calls = %d, want 0", len(store.calls))
	}
}

func TestServeHTTPPipelineRetryCap(t *testing.T) {
	store := &fakeStore{fixJobs: gitlabadmin.MaxFixAttempts}
	api := &fakeGitLab{pipelineMR: testPipelineMR}

	w := serve(t, store, api, request{event: "Pipeline Hook", body: pipelinePayload("claude")})
	if w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want 202", w.Code)
	}

	if len(store.calls) != 0 {
		t.Errorf("SubmitMessage calls = %d, want 0 (retry cap reached)", len(store.calls))
	}

	if len(api.comments) != 1 || !strings.Contains(api.comments[0], "human") {
		t.Errorf("comments = %v, want one asking a human to take over", api.comments)
	}
}

func TestServeHTTPPipelineResolveError(t *testing.T) {
	store := &fakeStore{fixJobsErr: errors.New("db down")}

	w := serve(t, store, &fakeGitLab{pipelineMR: testPipelineMR}, request{event: "Pipeline Hook", body: pipelinePayload("claude")})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}

	if len(store.calls) != 0 {
		t.Errorf("SubmitMessage calls = %d, want 0", len(store.calls))
	}
}

// signHeaders returns the headers GitLab sends with a delivery of body
// sent at sentAt and signed with signingToken. It signs on its own, as
// GitLab's docs say, rather than with the library the handler checks with.
func signHeaders(t *testing.T, signingToken, body string, sentAt time.Time) map[string]string {
	t.Helper()

	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(signingToken, "whsec_"))
	if err != nil {
		t.Fatal(err)
	}

	id := "msg_1"
	timestamp := strconv.FormatInt(sentAt.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "." + body))

	return map[string]string{
		"webhook-id":        id,
		"webhook-timestamp": timestamp,
		"webhook-signature": "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)),
	}
}

// TestServeHTTPSignedDeliveries checks how the handler checks signatures.
func TestServeHTTPSignedDeliveries(t *testing.T) {
	body := notePayload("Issue", "alice", "@claude fix it")
	now := time.Now()
	signed := signHeaders(t, testSigningToken, body, now)
	otherToken := "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))

	// with returns signed with some headers changed.
	with := func(changes map[string]string) map[string]string {
		h := maps.Clone(signed)
		maps.Copy(h, changes)

		return h
	}

	tests := []struct {
		name       string
		headers    map[string]string
		wantStatus int
	}{
		{"signed", signed, 202},
		{"one of several signatures matches", with(map[string]string{"webhook-signature": "v1,bm9wZQ== " + signed["webhook-signature"]}), 202},
		{"sent a minute ago", signHeaders(t, testSigningToken, body, now.Add(-time.Minute)), 202},
		{"secret token instead of a signature", map[string]string{"X-Gitlab-Token": testSigningToken}, 401},
		{"signature for another body", signHeaders(t, testSigningToken, "{}", now), 401},
		{"signed with another token", signHeaders(t, otherToken, body, now), 401},
		{"webhook-id changed", with(map[string]string{"webhook-id": "msg_2"}), 401},
		{"webhook-timestamp changed", with(map[string]string{"webhook-timestamp": strconv.FormatInt(now.Unix()+1, 10)}), 401},
		{"webhook-id missing", with(map[string]string{"webhook-id": ""}), 401},
		{"webhook-timestamp missing", with(map[string]string{"webhook-timestamp": ""}), 401},
		{"no v1 prefix", with(map[string]string{"webhook-signature": strings.TrimPrefix(signed["webhook-signature"], "v1,")}), 401},
		{"sent an hour ago", signHeaders(t, testSigningToken, body, now.Add(-time.Hour)), 401},
		{"sent an hour from now", signHeaders(t, testSigningToken, body, now.Add(time.Hour)), 401},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}

			w := serve(t, store, &fakeGitLab{}, request{event: "Note Hook", body: body, unsigned: true, headers: tt.headers})
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}

			wantCalls := 0
			if tt.wantStatus == 202 {
				wantCalls = 1
			}

			if len(store.calls) != wantCalls {
				t.Errorf("SubmitMessage calls = %d, want %d", len(store.calls), wantCalls)
			}
		})
	}
}
