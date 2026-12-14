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

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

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

type fakeProjectSecrets struct {
	secret string
	found  bool
	err    error
	asked  []int64
}

func (f *fakeProjectSecrets) GetProjectWebhookSecret(_ context.Context, projectID int64) (string, bool, error) {
	f.asked = append(f.asked, projectID)
	return f.secret, f.found, f.err
}

func (*fakeProjectSecrets) GetOrCreateProjectWebhookSecret(context.Context, int64) (string, error) {
	panic("unexpected GetOrCreateProjectWebhookSecret")
}

func (*fakeProjectSecrets) DeleteProjectWebhookSecret(context.Context, int64) error {
	panic("unexpected DeleteProjectWebhookSecret")
}

func (f *fakeStore) SubmitMessage(_ context.Context, j job.Job, m job.Message, deliveryID string) (storage.SubmitResult, error) {
	f.calls = append(f.calls, submitCall{j, m, deliveryID})
	return storage.SubmitResult{}, f.err
}

// fakeChecker lets everyone trigger the bot except deniedAuthor, and fails
// for errorAuthor. It records the (project, author) pairs it was asked about.
type fakeChecker struct {
	asked []string
}

const (
	deniedAuthor = "guest"
	errorAuthor  = "broken"
)

func (f *fakeChecker) CanTrigger(_ context.Context, projectID int64, username string) (bool, error) {
	f.asked = append(f.asked, fmt.Sprintf("%d/%s", projectID, username))
	if username == errorAuthor {
		return false, errors.New("gitlab down")
	}
	return username != deniedAuthor, nil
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

type request struct {
	method  string
	token   string
	event   string
	body    string
	headers map[string]string
}

func serve(t *testing.T, secret string, store *fakeStore, rq request) *httptest.ResponseRecorder {
	t.Helper()
	return serveReader(t, secret, store, rq, strings.NewReader(rq.body))
}

func serveReader(t *testing.T, secret string, store *fakeStore, rq request, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	method := rq.method
	if method == "" {
		method = http.MethodPost
	}
	r := httptest.NewRequest(method, "/webhook", body)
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
	NewHandler(secret, nil, testBot, store, &fakeChecker{}).ServeHTTP(w, r)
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
		{"malformed body is acknowledged", testSecret, request{token: testSecret, event: "Note Hook", body: "{not json"}, nil, 202, 0},
		{"unknown noteable type is acknowledged", testSecret, request{token: testSecret, event: "Note Hook", body: notePayload("Wiki", "alice", "@claude hi")}, nil, 202, 0},
		{"GET rejected", testSecret, request{method: http.MethodGet, token: testSecret, event: "Note Hook", body: mention}, nil, 405, 0},
		{"issue hook", testSecret, request{token: testSecret, event: "Issue Hook", body: issuePayload("alice")}, nil, 202, 1},
		{"confidential issue hook", testSecret, request{token: testSecret, event: "Confidential Issue Hook", body: issuePayload("alice")}, nil, 202, 1},
		{"issue hook by bot", testSecret, request{token: testSecret, event: "Issue Hook", body: issuePayload("claude")}, nil, 202, 0},
		{"merge request hook", testSecret, request{token: testSecret, event: "Merge Request Hook", body: mergeRequestPayload("alice")}, nil, 202, 1},
		{"merge request hook by bot", testSecret, request{token: testSecret, event: "Merge Request Hook", body: mergeRequestPayload("claude")}, nil, 202, 0},
		{"issue hook store error", testSecret, request{token: testSecret, event: "Issue Hook", body: issuePayload("alice")}, errors.New("db down"), 500, 1},
		{"matching note", testSecret, request{token: testSecret, event: "Note Hook", body: mention}, nil, 202, 1},
		{"matching confidential note", testSecret, request{token: testSecret, event: "Confidential Note Hook", body: mention}, nil, 202, 1},
		{"handled but non-matching", testSecret, request{token: testSecret, event: "Note Hook", body: notePayload("Issue", "alice", "no mention")}, nil, 202, 0},
		{"self-authored", testSecret, request{token: testSecret, event: "Note Hook", body: notePayload("Issue", "claude", "@claude hi")}, nil, 202, 0},
		{"store error", testSecret, request{token: testSecret, event: "Note Hook", body: mention}, errors.New("db down"), 500, 1},
		{"author may not trigger", testSecret, request{token: testSecret, event: "Note Hook", body: notePayload("Issue", deniedAuthor, "@claude hi")}, nil, 202, 0},
		{"assigner may not trigger", testSecret, request{token: testSecret, event: "Issue Hook", body: issuePayload(deniedAuthor)}, nil, 202, 0},
		{"reviewer requester may not trigger", testSecret, request{token: testSecret, event: "Merge Request Hook", body: mergeRequestPayload(deniedAuthor)}, nil, 202, 0},
		{"author check error", testSecret, request{token: testSecret, event: "Note Hook", body: notePayload("Issue", errorAuthor, "@claude hi")}, nil, 500, 0},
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

func TestProjectHandlerAuthenticatesWithProjectSignature(t *testing.T) {
	body := notePayload("Issue", "alice", "@claude fix it")
	for _, tt := range []struct {
		name       string
		secret     fakeProjectSecrets
		signingKey string
		signedBody string
		sentAt     time.Time
		wantStatus int
		wantCalls  int
	}{
		{"right signature", fakeProjectSecrets{secret: testSigningToken, found: true}, testSigningToken, body, time.Now(), 202, 1},
		{"wrong key", fakeProjectSecrets{secret: testSigningToken, found: true}, "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32)), body, time.Now(), 401, 0},
		{"modified body", fakeProjectSecrets{secret: testSigningToken, found: true}, testSigningToken, "{}", time.Now(), 401, 0},
		{"expired signature", fakeProjectSecrets{secret: testSigningToken, found: true}, testSigningToken, body, time.Now().Add(-time.Hour), 401, 0},
		{"unsigned with token", fakeProjectSecrets{secret: testSigningToken, found: true}, "", body, time.Now(), 401, 0},
		{"project has no managed hook", fakeProjectSecrets{}, testSigningToken, body, time.Now(), 401, 0},
		{"secret lookup error", fakeProjectSecrets{err: errors.New("db down")}, testSigningToken, body, time.Now(), 500, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			secrets := &tt.secret
			r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
			r.Header.Set("X-Gitlab-Event", "Note Hook")
			r.Header.Set("X-Gitlab-Token", testSigningToken)
			if tt.signingKey != "" {
				for k, v := range signedHeaders(t, tt.signingKey, tt.signedBody, tt.sentAt) {
					r.Header.Set(k, v)
				}
			}
			w := httptest.NewRecorder()
			NewProjectHandler(testBot, store, secrets, &fakeChecker{}).ServeHTTP(w, r)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if len(store.calls) != tt.wantCalls {
				t.Errorf("SubmitMessage calls = %d, want %d", len(store.calls), tt.wantCalls)
			}
			if len(secrets.asked) != 1 || secrets.asked[0] != 5 {
				t.Errorf("secret lookups = %v, want [5]", secrets.asked)
			}
		})
	}
}

func TestProjectHandlerBindsSignatureToJobProject(t *testing.T) {
	note := notePayload("Issue", "alice", "@claude fix it")
	issue := issuePayload("alice")
	mr := mergeRequestPayload("alice")
	tests := []struct {
		name       string
		event      string
		body       string
		wantStatus int
		wantCalls  int
		wantLookup bool
	}{
		{"matching note IDs", "Note Hook", note, 202, 1, true},
		{"note without nested ID", "Note Hook", strings.Replace(note, `"id":5,`, "", 1), 202, 1, true},
		{"issue with nested ID", "Issue Hook", issue, 202, 1, true},
		{"merge request with nested ID", "Merge Request Hook", mr, 202, 1, true},
		{"matching issue IDs", "Issue Hook", strings.Replace(issue, `"project":`, `"project_id":5,"project":`, 1), 202, 1, true},
		{"forged issue", "Issue Hook", strings.Replace(strings.Replace(issue, `"project":`, `"project_id":5,"project":`, 1), `"id":5,`, `"id":6,`, 1), 401, 0, false},
		{"forged merge request", "Merge Request Hook", strings.Replace(strings.Replace(mr, `"project":`, `"project_id":5,"project":`, 1), `"id":5,`, `"id":6,`, 1), 401, 0, false},
		{"forged note", "Note Hook", strings.Replace(note, `"id":5,`, `"id":6,`, 1), 401, 0, false},
		{"forged unhandled event", "Push Hook", `{"project_id":5,"project":{"id":6}}`, 401, 0, false},
		{"zero top-level ID", "Issue Hook", strings.Replace(issue, `"project":`, `"project_id":0,"project":`, 1), 401, 0, false},
		{"negative nested ID", "Note Hook", strings.Replace(note, `"id":5,`, `"id":-1,`, 1), 401, 0, false},
		{"missing IDs", "Note Hook", `{}`, 401, 0, false},
		{"missing note target ID", "Note Hook", strings.Replace(note, `"project_id":5,`, "", 1), 401, 0, true},
		{"missing issue target ID", "Issue Hook", strings.Replace(strings.Replace(issue, `"project":`, `"project_id":5,"project":`, 1), `"id":5,`, "", 1), 401, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			secrets := &fakeProjectSecrets{secret: testSigningToken, found: true}
			checker := &fakeChecker{}
			r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(tt.body))
			r.Header.Set("X-Gitlab-Event", tt.event)
			for k, v := range signedHeaders(t, testSigningToken, tt.body, time.Now()) {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			NewProjectHandler(testBot, store, secrets, checker).ServeHTTP(w, r)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if len(store.calls) != tt.wantCalls {
				t.Errorf("SubmitMessage calls = %d, want %d", len(store.calls), tt.wantCalls)
			}
			if tt.wantCalls == 0 && len(checker.asked) != 0 {
				t.Errorf("unexpected author checks: %v", checker.asked)
			}
			if tt.wantLookup && (len(secrets.asked) != 1 || secrets.asked[0] != 5) || !tt.wantLookup && len(secrets.asked) != 0 {
				t.Errorf("secret lookups = %v, want lookup for project 5: %t", secrets.asked, tt.wantLookup)
			}
		})
	}
}

// TestServeHTTPChecksAuthor checks that the handler asks about the event's
// author in the event's project, and only for events that address the bot.
func TestServeHTTPChecksAuthor(t *testing.T) {
	checker := &fakeChecker{}
	for _, body := range []string{
		notePayload("Issue", "alice", "@claude fix it"),
		notePayload("Issue", "alice", "no mention"),
	} {
		r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
		r.Header.Set("X-Gitlab-Token", testSecret)
		r.Header.Set("X-Gitlab-Event", "Note Hook")
		NewHandler(testSecret, nil, testBot, &fakeStore{}, checker).ServeHTTP(httptest.NewRecorder(), r)
	}
	if want := []string{"5/alice"}; !slices.Equal(checker.asked, want) {
		t.Errorf("checker asked about %q, want %q", checker.asked, want)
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
			wantMsg:      job.Message{Reason: job.ReasonMention, Author: "alice", Body: "@claude fix it", NoteID: 1244, DiscussionID: "abc123"},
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
			wantMsg:      job.Message{Reason: job.ReasonMention, Author: "bob", Body: "@claude review", NoteID: 1244, DiscussionID: "abc123"},
			wantDelivery: "idem_2",
		},
		{
			name: "no delivery headers",
			body: notePayload("Issue", "alice", "@claude fix it"),
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: "grp/proj", CloneURL: "http://example.com/grp/proj.git", Ref: "main",
			},
			wantMsg:      job.Message{Reason: job.ReasonMention, Author: "alice", Body: "@claude fix it", NoteID: 1244, DiscussionID: "abc123"},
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

func TestServeHTTPRejectsOversizedBody(t *testing.T) {
	store := &fakeStore{}
	body := strings.NewReader(strings.Repeat("a", maxBodyBytes+1))
	w := serveReader(t, testSecret, store, request{token: testSecret, event: "Note Hook"}, body)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
	if len(store.calls) != 0 {
		t.Errorf("SubmitMessage calls = %d, want 0", len(store.calls))
	}
}

func TestServeHTTPMethodNotAllowedSetsAllow(t *testing.T) {
	w := serve(t, testSecret, &fakeStore{}, request{method: http.MethodPut, token: testSecret})
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
		t.Errorf("status = %d, Allow = %q", w.Code, w.Header().Get("Allow"))
	}
}

func TestServeHTTPSubmitsIssueAndMergeRequestHooks(t *testing.T) {
	store := &fakeStore{}
	serve(t, testSecret, store, request{token: testSecret, event: "Issue Hook", body: issuePayload("alice")})
	serve(t, testSecret, store, request{token: testSecret, event: "Merge Request Hook", body: mergeRequestPayload("alice")})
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

// testSigningToken is a signing token as GitLab makes them: "whsec_" and a
// base64 32-byte key.
const testSigningToken = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw6U7H8tL+y4o="

// signedHeaders returns the headers GitLab sends with a delivery of body
// sent at sentAt and signed with signingToken. It signs on its own, as
// GitLab's docs say, rather than with the library the handler checks with.
func signedHeaders(t *testing.T, signingToken, body string, sentAt time.Time) map[string]string {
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

// TestServeHTTPSignedDeliveries checks how the handler authenticates
// deliveries signed with a signing token, alone or next to a secret token.
func TestServeHTTPSignedDeliveries(t *testing.T) {
	signing, err := standardwebhooks.NewWebhook(testSigningToken)
	if err != nil {
		t.Fatal(err)
	}
	body := notePayload("Issue", "alice", "@claude fix it")
	now := time.Now()
	signed := signedHeaders(t, testSigningToken, body, now)
	otherToken := "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))

	// with returns signed with some headers changed.
	with := func(changes map[string]string) map[string]string {
		h := maps.Clone(signed)
		maps.Copy(h, changes)
		return h
	}

	tests := []struct {
		name       string
		secret     string
		signing    *standardwebhooks.Webhook
		token      string
		headers    map[string]string
		wantStatus int
	}{
		{"signed", "", signing, "", signed, 202},
		{"signed, with a secret too", testSecret, signing, "", signed, 202},
		{"one of several signatures matches", "", signing, "", with(map[string]string{"webhook-signature": "v1,bm9wZQ== " + signed["webhook-signature"]}), 202},
		{"sent a minute ago", "", signing, "", signedHeaders(t, testSigningToken, body, now.Add(-time.Minute)), 202},
		{"unsigned, signing token only", "", signing, "", nil, 401},
		{"unsigned, signing token only, any token", "", signing, "anything", nil, 401},
		{"unsigned, right token, signing token too", testSecret, signing, testSecret, nil, 202},
		{"signature for another body", "", signing, "", signedHeaders(t, testSigningToken, "{}", now), 401},
		{"signed with another token", "", signing, "", signedHeaders(t, otherToken, body, now), 401},
		{"webhook-id changed", "", signing, "", with(map[string]string{"webhook-id": "msg_2"}), 401},
		{"webhook-timestamp changed", "", signing, "", with(map[string]string{"webhook-timestamp": strconv.FormatInt(now.Unix()+1, 10)}), 401},
		{"webhook-id missing", "", signing, "", with(map[string]string{"webhook-id": ""}), 401},
		{"webhook-timestamp missing", "", signing, "", with(map[string]string{"webhook-timestamp": ""}), 401},
		{"no v1 prefix", "", signing, "", with(map[string]string{"webhook-signature": strings.TrimPrefix(signed["webhook-signature"], "v1,")}), 401},
		{"wrong signature with right token", testSecret, signing, testSecret, signedHeaders(t, testSigningToken, "{}", now), 401},
		{"sent an hour ago", "", signing, "", signedHeaders(t, testSigningToken, body, now.Add(-time.Hour)), 401},
		{"sent an hour from now", "", signing, "", signedHeaders(t, testSigningToken, body, now.Add(time.Hour)), 401},
		{"signed but no signing token, no secret", "", nil, "", signed, 401},
		{"signed but no signing token, right token", testSecret, nil, testSecret, signed, 202},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
			r.Header.Set("X-Gitlab-Event", "Note Hook")
			if tt.token != "" {
				r.Header.Set("X-Gitlab-Token", tt.token)
			}
			for k, v := range tt.headers {
				r.Header.Set(k, v)
			}
			store := &fakeStore{}
			w := httptest.NewRecorder()
			NewHandler(tt.secret, tt.signing, testBot, store, &fakeChecker{}).ServeHTTP(w, r)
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
