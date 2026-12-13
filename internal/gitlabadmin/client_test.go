package gitlabadmin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testAdminToken = "glpat-admin-secret"

// testUsers are the users the fake GitLab knows, by username.
var testUsers = map[string]int64{"claude": 12, "alice": 4, "bob": 5, "carol": 6, "dave": 8}

// testMembers are the members of project 7 (members/all, so inherited ones
// too): user ID to access level and state. dave is not a member.
var testMembers = map[int64]struct {
	level int
	state string
}{
	4: {30, "active"},  // alice: Developer
	5: {20, "active"},  // bob: Reporter
	6: {40, "blocked"}, // carol: Maintainer, but blocked
}

// fakeGitLab answers the API calls the Client makes, and records the
// token-creation request body and the revoked token IDs.
type fakeGitLab struct {
	t           *testing.T
	createBody  map[string]any
	revoked     []string
	createReply string // JSON reply to the create call
}

func (f *fakeGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("PRIVATE-TOKEN") != testAdminToken {
		writeJSON(w, http.StatusUnauthorized, `{"message":"401 Unauthorized"}`)
		return
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/api/v4/users":
		name := r.URL.Query().Get("username")
		if id, ok := testUsers[name]; ok {
			writeJSON(w, http.StatusOK, fmt.Sprintf(`[{"id":%d,"username":%q}]`, id, name))
		} else {
			writeJSON(w, http.StatusOK, `[]`)
		}
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v4/projects/7/members/all/"):
		var id int64
		_, _ = fmt.Sscan(strings.TrimPrefix(path, "/api/v4/projects/7/members/all/"), &id)
		m, ok := testMembers[id]
		if !ok {
			writeJSON(w, http.StatusNotFound, `{"message":"404 Not found"}`)
			return
		}
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":%d,"access_level":%d,"state":%q}`, id, m.level, m.state))
	case r.Method == http.MethodPost && path == "/api/v4/users/12/personal_access_tokens":
		if err := json.NewDecoder(r.Body).Decode(&f.createBody); err != nil {
			f.t.Errorf("create: decode body: %v", err)
		}
		writeJSON(w, http.StatusCreated, f.createReply)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/api/v4/personal_access_tokens/"):
		f.revoked = append(f.revoked, strings.TrimPrefix(path, "/api/v4/personal_access_tokens/"))
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusNotFound, `{"message":"404 Not Found"}`)
	}
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func startFakeGitLab(t *testing.T) (*fakeGitLab, string) {
	f := &fakeGitLab{t: t, createReply: `{"id":99,"token":"glpat-job-secret"}`}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func makeClient(t *testing.T, url, adminToken, botUsername string) *Client {
	t.Helper()
	c, err := NewClient(url, adminToken, botUsername, time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}
