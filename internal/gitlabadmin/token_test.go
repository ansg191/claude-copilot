package gitlabadmin

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// scope is a granular scope of a token-creation request.
type scope struct {
	Access      string   `json:"access"`
	ProjectIDs  []int64  `json:"project_ids"`
	Permissions []string `json:"permissions"`
}

// decodeScopes returns the granular scopes of a token-creation request.
func decodeScopes(t *testing.T, body map[string]any) []scope {
	t.Helper()

	raw, _ := json.Marshal(body["granular_scopes"])

	var scopes []scope
	if err := json.Unmarshal(raw, &scopes); err != nil {
		t.Fatal(err)
	}

	return scopes
}

func TestCreateJobToken(t *testing.T) {
	f, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")

	tok, err := c.CreateJobToken(t.Context(), "claude-copilot-job-5", 7, "alice", true)
	if err != nil {
		t.Fatalf("CreateJobToken: %v", err)
	}

	if tok != (Token{ID: 99, Value: "glpat-job-secret"}) {
		t.Errorf("token = %+v", tok)
	}

	if f.createBody["name"] != "claude-copilot-job-5" {
		t.Errorf("name = %v", f.createBody["name"])
	}

	if want := makeExpiryDate(time.Now(), time.Hour).Format(time.DateOnly); f.createBody["expires_at"] != want {
		t.Errorf("expires_at = %v, want %s", f.createBody["expires_at"], want)
	}

	if _, ok := f.createBody["scopes"]; ok {
		t.Error("request has legacy scopes")
	}

	scopes := decodeScopes(t, f.createBody)
	if len(scopes) < 2 {
		t.Fatalf("granular_scopes = %+v, want at least 2", scopes)
	}

	if scopes[0].Access != "user" || !slices.Equal(scopes[0].Permissions, []string{"execute_mcp_tool"}) {
		t.Errorf("user scope = %+v", scopes[0])
	}

	checkProjectScope(t, &scopes[1])
	checkReadScopes(t, scopes[2:])
}

// checkProjectScope checks that the scope of the job's project, 7, lets the
// job work there.
func checkProjectScope(t *testing.T, project *scope) {
	t.Helper()

	if project.Access != "selected_memberships" || !slices.Equal(project.ProjectIDs, []int64{7}) {
		t.Errorf("project scope = %+v, want selected_memberships of project 7 only", project)
	}

	for _, p := range []string{"download_code", "push_code", "create_merge_request", "create_work_item"} {
		if !slices.Contains(project.Permissions, p) {
			t.Errorf("project scope lacks %s", p)
		}
	}
}

// checkReadScopes checks that the scopes of other projects only read.
func checkReadScopes(t *testing.T, scopes []scope) {
	t.Helper()

	for _, s := range scopes {
		if s.Access != "selected_memberships" {
			t.Errorf("read scope = %+v, want selected_memberships", s)
		}

		for _, p := range s.Permissions {
			if !strings.HasPrefix(p, "read_") && p != "download_code" {
				t.Errorf("read scope of projects %v has %s", s.ProjectIDs, p)
			}
		}
	}
}

// TestCreateJobTokenNoPush checks that a token that may not push (a job on a
// merge request from a fork) has no push_code anywhere, but can still clone
// and comment.
func TestCreateJobTokenNoPush(t *testing.T) {
	f, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")

	if _, err := c.CreateJobToken(t.Context(), "n", 7, "alice", false); err != nil {
		t.Fatalf("CreateJobToken: %v", err)
	}

	scopes := decodeScopes(t, f.createBody)
	for _, s := range scopes {
		if slices.Contains(s.Permissions, "push_code") {
			t.Errorf("scope %+v has push_code", s)
		}
	}

	for _, p := range []string{"download_code", "create_merge_request"} {
		if !slices.Contains(scopes[1].Permissions, p) {
			t.Errorf("project scope lacks %s", p)
		}
	}
}

// TestCreateJobTokenReadAccess checks which other projects a job token may
// read. See testProjects and testReporterOf for the setup.
func TestCreateJobTokenReadAccess(t *testing.T) {
	for _, tc := range []struct {
		name      string
		projectID int64
		asker     string
		full      []int64 // read code, issues and merge requests
		codeOnly  []int64 // read code only
	}{
		{
			name: "private job project", projectID: 7, asker: "alice",
			full:     []int64{20, 21},   // alice is a Reporter
			codeOnly: []int64{8, 9, 22}, // public or internal; not 23 (private) or 24 (members-only code)
		},
		{
			name: "external asker", projectID: 7, asker: "eve",
			codeOnly: []int64{8, 21}, // public only
		},
		{
			name: "internal job project", projectID: 9, asker: "alice",
			full:     []int64{21},    // not 20: private
			codeOnly: []int64{8, 22}, // not 7: private
		},
		{
			name: "public job project", projectID: 8, asker: "alice",
			full: []int64{21}, // the only other public project alice can read
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, url := startFakeGitLab(t)

			c := makeClient(t, url, testAdminToken, "claude")
			if _, err := c.CreateJobToken(t.Context(), "n", tc.projectID, tc.asker, true); err != nil {
				t.Fatalf("CreateJobToken: %v", err)
			}

			full, codeOnly := splitReadScopes(t, decodeScopes(t, f.createBody)[2:])
			if !slices.Equal(full, tc.full) {
				t.Errorf("full read access to %v, want %v", full, tc.full)
			}

			if !slices.Equal(codeOnly, tc.codeOnly) {
				t.Errorf("code read access to %v, want %v", codeOnly, tc.codeOnly)
			}
		})
	}
}

// splitReadScopes returns the projects that scopes let a token read fully
// (code, issues and merge requests), and those whose code only.
func splitReadScopes(t *testing.T, scopes []scope) (full, codeOnly []int64) {
	t.Helper()

	for _, s := range scopes {
		switch {
		case slices.Equal(s.Permissions, readPermissions):
			full = s.ProjectIDs
		case slices.Equal(s.Permissions, codeReadPermissions):
			codeOnly = s.ProjectIDs
		default:
			t.Errorf("unexpected scope %+v", s)
		}
	}

	return full, codeOnly
}

func TestCreateJobTokenErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		bot, admin, reply string
		asker             string
		projectID         int64
		want              string
	}{
		"unknown bot":     {bot: "nobody", want: `no bot user named "nobody"`},
		"unknown asker":   {asker: "nobody", want: `no user named "nobody"`},
		"unknown project": {projectID: 404, want: "get project 404"},
		"bad admin":       {admin: "wrong", want: "401"},
		"empty token":     {reply: `{"id":99}`, want: "no token"},
		"invalid reply":   {reply: `not json`, want: "create token"},
	} {
		t.Run(name, func(t *testing.T) {
			// Each case changes one thing; the rest are valid.
			tc.bot = cmp.Or(tc.bot, "claude")
			tc.admin = cmp.Or(tc.admin, testAdminToken)
			tc.asker = cmp.Or(tc.asker, "alice")
			tc.projectID = cmp.Or(tc.projectID, 7)

			f, url := startFakeGitLab(t)
			if tc.reply != "" {
				f.createReply = tc.reply
			}

			c := makeClient(t, url, tc.admin, tc.bot)

			_, err := c.CreateJobToken(t.Context(), "n", tc.projectID, tc.asker, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}

			if strings.Contains(err.Error(), testAdminToken) {
				t.Errorf("admin token in error: %v", err)
			}
		})
	}
}

func TestRevokeToken(t *testing.T) {
	f, url := startFakeGitLab(t)
	if err := makeClient(t, url, testAdminToken, "claude").RevokeToken(t.Context(), 99); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}

	if !slices.Equal(f.revoked, []string{"99"}) {
		t.Errorf("revoked = %v, want [99]", f.revoked)
	}

	err := makeClient(t, url, "wrong", "claude").RevokeToken(t.Context(), 99)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("RevokeToken with a bad admin token: err = %v, want 401", err)
	}
}

func TestMakeExpiryDate(t *testing.T) {
	for _, tc := range []struct {
		now      string
		lifetime time.Duration
		want     string
	}{
		{"2026-12-13T02:48:00Z", time.Hour, "2026-12-14"},
		{"2026-12-13T23:30:00Z", time.Hour, "2026-12-15"},      // the hour ends on the 14th
		{"2026-12-12T18:48:00-08:00", time.Hour, "2026-12-14"}, // already the 13th in UTC
		{"2026-12-13T02:48:00Z", 48 * time.Hour, "2026-12-16"},
	} {
		now, err := time.Parse(time.RFC3339, tc.now)
		if err != nil {
			t.Fatal(err)
		}

		got := makeExpiryDate(now, tc.lifetime)
		if got.Location() != time.UTC || got.Format(time.DateOnly) != tc.want {
			t.Errorf("makeExpiryDate(%s, %v) = %v, want %s UTC", tc.now, tc.lifetime, got, tc.want)
		}
	}
}
