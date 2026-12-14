package claudeproxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const (
	realAPIKey     = "sk-ant-api03-real-key"
	realOAuthToken = "sk-ant-oat01-real-token"
)

const testJobID = 42

// fakeStore keeps token hashes in memory. A job's token is found until
// endJob.
type fakeStore struct {
	err error // returned by every call

	mu    sync.Mutex
	jobs  map[string]int64 // token hash -> job
	ended map[int64]bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{jobs: map[string]int64{}, ended: map[int64]bool{}}
}

func (f *fakeStore) SetClaudeToken(_ context.Context, jobID int64, sha256 []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return f.err
	}

	f.jobs[string(sha256)] = jobID

	return nil
}

func (f *fakeStore) FindClaudeTokenJob(_ context.Context, sha256 []byte) (jobID int64, found bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return 0, false, f.err
	}

	jobID, ok := f.jobs[string(sha256)]
	if !ok || f.ended[jobID] {
		return 0, false, nil
	}

	return jobID, true, nil
}

func (f *fakeStore) endJob(jobID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.ended[jobID] = true
}

// createToken creates a token for testJobID.
func createToken(t *testing.T, p *Proxy) string {
	t.Helper()

	token, err := p.CreateToken(t.Context(), testJobID)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	return token
}

// upstreamRequest is what the fake Anthropic got.
type upstreamRequest struct {
	path   string
	header http.Header
	body   string
}

// startUpstream starts a fake Anthropic that records each request in got
// and answers with status and body.
func startUpstream(t *testing.T, status int, body string) (u *url.URL, got chan upstreamRequest) {
	t.Helper()

	got = make(chan upstreamRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- upstreamRequest{path: r.URL.Path, header: r.Header.Clone(), body: string(b)}

		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	return u, got
}

// sendRequest sends a POST to the proxy at path, with header, and returns
// the response's status and body.
func sendRequest(t *testing.T, p *Proxy, path string, header http.Header) (status int, body string) {
	t.Helper()

	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}

	req.Header = header

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(b)
}

func TestForwardsWithAPIKey(t *testing.T) {
	upstream, got := startUpstream(t, http.StatusOK, `{"id":"msg_1"}`)
	p := NewProxy(upstream, realAPIKey, realOAuthToken, newFakeStore())

	token := createToken(t, p)
	if !strings.HasPrefix(token, apiKeyPrefix) {
		t.Errorf("token = %q, want prefix %q", token, apiKeyPrefix)
	}

	if env := p.CredentialEnv(); env != "ANTHROPIC_API_KEY" {
		t.Errorf("CredentialEnv() = %q, want ANTHROPIC_API_KEY", env)
	}

	status, body := sendRequest(t, p, "/v1/messages", http.Header{
		"X-Api-Key":         {token},
		"Anthropic-Beta":    {"a,b"},
		"Anthropic-Version": {"2023-06-01"},
	})
	if status != http.StatusOK || body != `{"id":"msg_1"}` {
		t.Errorf("response = %d %q, want 200 from upstream", status, body)
	}

	r := <-got
	if r.path != "/v1/messages" {
		t.Errorf("upstream path = %q", r.path)
	}

	if v := r.header.Get("X-Api-Key"); v != realAPIKey {
		t.Errorf("upstream x-api-key = %q, want the real key", v)
	}

	if v := r.header.Get("Authorization"); v != "" {
		t.Errorf("upstream Authorization = %q, want none", v)
	}

	if v := r.header.Get("Anthropic-Beta"); v != "a,b" {
		t.Errorf("upstream anthropic-beta = %q, want it unchanged", v)
	}

	if v := r.header.Get("Anthropic-Version"); v != "2023-06-01" {
		t.Errorf("upstream anthropic-version = %q, want it unchanged", v)
	}

	if r.body != `{"model":"m"}` {
		t.Errorf("upstream body = %q, want it unchanged", r.body)
	}
}

func TestForwardsWithOAuthToken(t *testing.T) {
	upstream, got := startUpstream(t, http.StatusOK, `{}`)
	p := NewProxy(upstream, "", realOAuthToken, newFakeStore())

	token := createToken(t, p)
	if !strings.HasPrefix(token, oauthPrefix) {
		t.Errorf("token = %q, want prefix %q", token, oauthPrefix)
	}

	if env := p.CredentialEnv(); env != "CLAUDE_CODE_OAUTH_TOKEN" {
		t.Errorf("CredentialEnv() = %q, want CLAUDE_CODE_OAUTH_TOKEN", env)
	}

	status, _ := sendRequest(t, p, "/v1/messages/count_tokens", http.Header{"Authorization": {"Bearer " + token}})
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}

	r := <-got
	if v := r.header.Get("Authorization"); v != "Bearer "+realOAuthToken {
		t.Errorf("upstream Authorization = %q, want the real token", v)
	}

	if v := r.header.Get("X-Api-Key"); v != "" {
		t.Errorf("upstream x-api-key = %q, want none", v)
	}
}

func TestPassesErrorsThrough(t *testing.T) {
	upstream, _ := startUpstream(t, http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error"}}`)
	p := NewProxy(upstream, realAPIKey, "", newFakeStore())
	token := createToken(t, p)

	status, body := sendRequest(t, p, "/v1/messages", http.Header{"X-Api-Key": {token}})
	if status != http.StatusTooManyRequests || !strings.Contains(body, "rate_limit_error") {
		t.Errorf("response = %d %q, want upstream's 429 unchanged", status, body)
	}
}

func TestRejectsUnknownAndEndedTokens(t *testing.T) {
	upstream, got := startUpstream(t, http.StatusOK, `{}`)
	store := newFakeStore()
	p := NewProxy(upstream, realAPIKey, "", store)
	ended := createToken(t, p)

	store.endJob(testJobID)

	for _, token := range []string{"", "sk-ant-api03-made-up", ended} {
		status, body := sendRequest(t, p, "/v1/messages", http.Header{"X-Api-Key": {token}})
		if status != http.StatusUnauthorized || !strings.Contains(body, "authentication_error") {
			t.Errorf("token %q: response = %d %q, want 401", token, status, body)
		}
	}

	if len(got) != 0 {
		t.Error("a request reached upstream")
	}
}

func TestRejectsOtherPaths(t *testing.T) {
	upstream, got := startUpstream(t, http.StatusOK, `{}`)
	p := NewProxy(upstream, realAPIKey, "", newFakeStore())
	token := createToken(t, p)

	for _, path := range []string{"/v1/models", "/v1/messages/batches", "/api/oauth/profile", "/v1/messages/../models"} {
		status, _ := sendRequest(t, p, path, http.Header{"X-Api-Key": {token}})
		if status != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", path, status)
		}
	}

	if len(got) != 0 {
		t.Error("a request reached upstream")
	}
}

// TestStreams checks that each event reaches the client as soon as
// upstream sends it, not when the response ends.
func TestStreams(t *testing.T) {
	next := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: one\n\n")
		w.(http.Flusher).Flush()
		<-next // the client must get event one before this returns

		_, _ = io.WriteString(w, "event: two\n\n")
	}))
	defer srv.Close()

	upstream, _ := url.Parse(srv.URL)
	p := NewProxy(upstream, realAPIKey, "", newFakeStore())
	token := createToken(t, p)

	proxy := httptest.NewServer(p)
	defer proxy.Close()

	req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set("X-Api-Key", token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	lines := bufio.NewReader(resp.Body)
	if line, _ := lines.ReadString('\n'); line != "event: one\n" {
		t.Fatalf("first line = %q", line)
	}

	close(next)

	rest, _ := io.ReadAll(lines)
	if string(rest) != "\nevent: two\n\n" {
		t.Errorf("rest = %q", rest)
	}
}

func TestCreateTokenStoresOnlyTheHash(t *testing.T) {
	store := newFakeStore()
	p := NewProxy(&url.URL{}, realAPIKey, "", store)

	token := createToken(t, p)
	for hash, jobID := range store.jobs {
		if strings.Contains(hash, token) || jobID != testJobID {
			t.Errorf("stored %q for job %d; want the hash for job %d", hash, jobID, testJobID)
		}
	}
}

func TestCreateTokenFailsWithTheStore(t *testing.T) {
	store := newFakeStore()
	store.err = errors.New("lease lost")

	p := NewProxy(&url.URL{}, realAPIKey, "", store)
	if token, err := p.CreateToken(t.Context(), testJobID); err == nil {
		t.Errorf("CreateToken = %q, nil; want the store's error", token)
	}
}

func TestStoreErrorRejectsRequest(t *testing.T) {
	upstream, got := startUpstream(t, http.StatusOK, `{}`)
	store := newFakeStore()
	p := NewProxy(upstream, realAPIKey, "", store)
	token := createToken(t, p)
	store.err = errors.New("database down")

	status, _ := sendRequest(t, p, "/v1/messages", http.Header{"X-Api-Key": {token}})
	if status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", status)
	}

	if len(got) != 0 {
		t.Error("a request reached upstream")
	}
}
