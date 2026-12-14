package gitlabadmin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testAdminToken = "glpat-admin-secret"

// testUsers are the users the fake GitLab knows, by username.
var testUsers = map[string]int64{"claude": 12, "alice": 4, "bob": 5, "carol": 6, "dave": 8, "eve": 10}

// testExternal are the external users: they cannot see internal projects
// unless they are members.
var testExternal = map[int64]bool{10: true}

// testProjects are the projects the fake GitLab knows: visibility and
// repository_access_level.
var testProjects = map[int64][2]string{
	7:  {"private", "enabled"},
	8:  {"public", "enabled"},
	9:  {"internal", "enabled"},
	20: {"private", "enabled"},
	21: {"public", "enabled"},
	22: {"internal", "enabled"},
	23: {"private", "enabled"},
	24: {"public", "private"}, // only members may read the code
}

// testReporterOf lists, by user ID, the projects where the user is a
// Reporter or above. The bot is in all of them; eve is in none.
var testReporterOf = map[int64][]int64{
	12: {7, 8, 9, 20, 21, 22, 23, 24},
	4:  {7, 20, 21},
}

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
			writeJSON(w, http.StatusOK, fmt.Sprintf(`[{"id":%d,"username":%q,"external":%t}]`, id, name, testExternal[id]))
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
	case r.Method == http.MethodGet && path == "/api/v4/projects":
		q := r.URL.Query()
		if q.Get("membership") != "true" || q.Get("min_access_level") != "20" {
			f.t.Errorf("list projects: query %v, want membership=true&min_access_level=20", q)
		}
		sudo, _ := strconv.ParseInt(r.Header.Get("Sudo"), 10, 64)
		var list []string
		for _, id := range slices.Sorted(slices.Values(testReporterOf[sudo])) {
			list = append(list, makeProjectJSON(id))
		}
		writeJSON(w, http.StatusOK, "["+strings.Join(list, ",")+"]")
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v4/projects/"):
		id, err := strconv.ParseInt(strings.TrimPrefix(path, "/api/v4/projects/"), 10, 64)
		if _, ok := testProjects[id]; err != nil || !ok {
			writeJSON(w, http.StatusNotFound, `{"message":"404 Project Not Found"}`)
			return
		}
		writeJSON(w, http.StatusOK, makeProjectJSON(id))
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

func makeProjectJSON(id int64) string {
	p := testProjects[id]
	return fmt.Sprintf(`{"id":%d,"visibility":%q,"repository_access_level":%q,"http_url_to_repo":"https://gitlab.example.com/p%d.git"}`, id, p[0], p[1], id)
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
