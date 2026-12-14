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

// testDeveloperOf lists, by user ID, the projects where the user is a
// Developer or above.
var testDeveloperOf = map[int64][]int64{
	12: {7, 8},
}

// testGroupProjects lists the projects of each group, subgroups included.
var testGroupProjects = map[int64][]int64{
	3: {7, 9},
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
// token-creation request body and the revoked token IDs. It keeps project
// 7's webhooks in hooks. mergeRequests are the merge requests of project 7,
// by IID; listBranch filters them by source branch.
type fakeGitLab struct {
	t             *testing.T
	createBody    map[string]any
	revoked       []string
	createReply   string // JSON reply to the create call
	hooks         []fakeHook
	nextHookID    int64
	mergeRequests map[int64]fakeMR
	notes         []string // bodies of notes posted on merge requests
}

// fakeMR is a merge request of project 7.
type fakeMR struct {
	iid            int64
	state          string
	author         string
	sha            string
	sourceBranch   string
	targetBranch   string
	sourceProject  int64
	targetProject  int64
}

// fakeHook is a webhook of project 7. body is the last request that added
// or changed it.
type fakeHook struct {
	id   int64
	url  string
	body map[string]any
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
		serveUser(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v4/projects/7/members/all/"):
		serveMember(w, r)
	case r.Method == http.MethodGet && path == "/api/v4/projects":
		f.serveProjectList(w, r)
	case r.Method == http.MethodGet && path == "/api/v4/groups/3/projects":
		f.serveGroupProjects(w, r)
	case strings.HasPrefix(path, "/api/v4/projects/7/hooks"):
		f.serveHooks(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v4/projects/7/merge_requests/"):
		f.serveMR(w, r)
	case r.Method == http.MethodGet && path == "/api/v4/projects/7/merge_requests":
		f.serveMRList(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/api/v4/projects/7/merge_requests/"):
		f.serveMRNote(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v4/projects/"):
		serveProject(w, r)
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

// serveUser answers a lookup of a user by username.
func serveUser(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("username")

	id, ok := testUsers[name]
	if !ok {
		writeJSON(w, http.StatusOK, `[]`)
		return
	}

	writeJSON(w, http.StatusOK, fmt.Sprintf(`[{"id":%d,"username":%q,"external":%t}]`, id, name, testExternal[id]))
}

// serveMember answers a lookup of one member of project 7.
func serveMember(w http.ResponseWriter, r *http.Request) {
	var id int64

	_, _ = fmt.Sscan(strings.TrimPrefix(r.URL.Path, "/api/v4/projects/7/members/all/"), &id)

	m, ok := testMembers[id]
	if !ok {
		writeJSON(w, http.StatusNotFound, `{"message":"404 Not found"}`)
		return
	}

	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":%d,"access_level":%d,"state":%q}`, id, m.level, m.state))
}

// serveProjectList answers a list of the projects the Sudo user is a member
// of, at the access level the query asks for.
func (f *fakeGitLab) serveProjectList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sudo, _ := strconv.ParseInt(r.Header.Get("Sudo"), 10, 64)

	var ids []int64

	switch {
	case q.Get("membership") != "true":
		f.t.Errorf("list projects: query %v, want membership=true", q)
	case q.Get("min_access_level") == "20":
		ids = testReporterOf[sudo]
	case q.Get("min_access_level") == "30":
		ids = testDeveloperOf[sudo]
	default:
		f.t.Errorf("list projects: query %v, want min_access_level 20 or 30", q)
	}

	writeJSON(w, http.StatusOK, makeProjectListJSON(ids))
}

// serveGroupProjects answers a list of group 3's projects.
func (f *fakeGitLab) serveGroupProjects(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("include_subgroups") != "true" {
		f.t.Errorf("list group projects: query %v, want include_subgroups=true", r.URL.Query())
	}

	writeJSON(w, http.StatusOK, makeProjectListJSON(testGroupProjects[3]))
}

// serveProject answers a lookup of one project by ID.
func serveProject(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v4/projects/"), 10, 64)
	if _, ok := testProjects[id]; err != nil || !ok {
		writeJSON(w, http.StatusNotFound, `{"message":"404 Project Not Found"}`)
		return
	}

	writeJSON(w, http.StatusOK, makeProjectJSON(id))
}

// serveHooks answers the calls on project 7's webhooks.
func (f *fakeGitLab) serveHooks(w http.ResponseWriter, r *http.Request) {
	var hookID int64
	if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v4/projects/7/hooks/"); ok {
		hookID, _ = strconv.ParseInt(rest, 10, 64)
	}

	i := slices.IndexFunc(f.hooks, func(h fakeHook) bool { return h.id == hookID })
	if hookID != 0 && i < 0 {
		writeJSON(w, http.StatusNotFound, `{"message":"404 Not Found"}`)
		return
	}

	switch r.Method {
	case http.MethodGet:
		var list []string
		for _, h := range f.hooks {
			list = append(list, fmt.Sprintf(`{"id":%d,"url":%q}`, h.id, h.url))
		}

		writeJSON(w, http.StatusOK, "["+strings.Join(list, ",")+"]")
	case http.MethodPost:
		body := f.decodeBody(r)
		f.nextHookID++
		h := fakeHook{id: f.nextHookID, url: fmt.Sprint(body["url"]), body: body}
		f.hooks = append(f.hooks, h)
		writeJSON(w, http.StatusCreated, fmt.Sprintf(`{"id":%d,"url":%q}`, h.id, h.url))
	case http.MethodPut:
		body := f.decodeBody(r)
		f.hooks[i].url = fmt.Sprint(body["url"])
		f.hooks[i].body = body
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":%d,"url":%q}`, hookID, f.hooks[i].url))
	case http.MethodDelete:
		f.hooks = slices.Delete(f.hooks, i, i+1)

		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeGitLab) decodeBody(r *http.Request) map[string]any {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("%s %s: decode body: %v", r.Method, r.URL.Path, err)
	}

	return body
}

// serveMR answers a lookup of one merge request of project 7 by IID.
func (f *fakeGitLab) serveMR(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/7/merge_requests/")

	var iid int64
	if _, err := fmt.Sscan(rest, &iid); err != nil {
		writeJSON(w, http.StatusNotFound, `{"message":"404 Not Found"}`)
		return
	}

	mr, ok := f.mergeRequests[iid]
	if !ok {
		writeJSON(w, http.StatusNotFound, `{"message":"404 Not Found"}`)
		return
	}

	writeJSON(w, http.StatusOK, makeMRJSON(mr))
}

// serveMRList answers a list of project 7's merge requests, filtered by the
// state and source_branch the query asks for.
func (f *fakeGitLab) serveMRList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state, branch := q.Get("state"), q.Get("source_branch")

	var list []string

	for _, mr := range f.mergeRequests {
		if (state == "" || mr.state == state) && (branch == "" || mr.sourceBranch == branch) {
			list = append(list, makeMRJSON(mr))
		}
	}

	writeJSON(w, http.StatusOK, "["+strings.Join(list, ",")+"]")
}

// serveMRNote records a note posted on a merge request of project 7.
func (f *fakeGitLab) serveMRNote(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/notes") {
		writeJSON(w, http.StatusNotFound, `{"message":"404 Not Found"}`)
		return
	}

	body := f.decodeBody(r)
	f.notes = append(f.notes, fmt.Sprint(body["body"]))

	writeJSON(w, http.StatusCreated, `{"id":1}`)
}

// makeMRJSON renders mr as the API would.
func makeMRJSON(mr fakeMR) string {
	return fmt.Sprintf(`{"iid":%d,"state":%q,"author":{"username":%q},"sha":%q,`+
		`"source_branch":%q,"target_branch":%q,"source_project_id":%d,"target_project_id":%d}`,
		mr.iid, mr.state, mr.author, mr.sha, mr.sourceBranch, mr.targetBranch, mr.sourceProject, mr.targetProject)
}

func makeProjectListJSON(ids []int64) string {
	var list []string
	for _, id := range slices.Sorted(slices.Values(ids)) {
		list = append(list, makeProjectJSON(id))
	}

	return "[" + strings.Join(list, ",") + "]"
}

func makeProjectJSON(id int64) string {
	p := testProjects[id]
	return fmt.Sprintf(`{"id":%d,"visibility":%q,"repository_access_level":%q,"http_url_to_repo":"https://gitlab.example.com/p%d.git"}`, id, p[0], p[1], id)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func startFakeGitLab(t *testing.T) (f *fakeGitLab, baseURL string) {
	f = &fakeGitLab{t: t, createReply: `{"id":99,"token":"glpat-job-secret"}`}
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
