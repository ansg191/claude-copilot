package gitlabadmin

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCreateProjectToken(t *testing.T) {
	f, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")

	tok, err := c.CreateProjectToken(context.Background(), "claude-copilot-job-5", 7)
	if err != nil {
		t.Fatalf("CreateProjectToken: %v", err)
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

	// Round-trip the scopes through JSON to compare them as Go values.
	type scope struct {
		Access      string   `json:"access"`
		ProjectIDs  []int64  `json:"project_ids"`
		Permissions []string `json:"permissions"`
	}
	raw, _ := json.Marshal(f.createBody["granular_scopes"])
	var scopes []scope
	if err := json.Unmarshal(raw, &scopes); err != nil {
		t.Fatal(err)
	}
	if len(scopes) != 2 {
		t.Fatalf("granular_scopes = %+v, want 2", scopes)
	}
	if scopes[0].Access != "user" || !slices.Equal(scopes[0].Permissions, []string{"execute_mcp_tool"}) {
		t.Errorf("user scope = %+v", scopes[0])
	}
	project := scopes[1]
	if project.Access != "selected_memberships" || !slices.Equal(project.ProjectIDs, []int64{7}) {
		t.Errorf("project scope = %+v, want selected_memberships of project 7 only", project)
	}
	for _, p := range []string{"download_code", "push_code", "create_merge_request", "create_work_item"} {
		if !slices.Contains(project.Permissions, p) {
			t.Errorf("project scope lacks %s", p)
		}
	}
}

func TestCreateProjectTokenErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		bot, admin, reply string
		want              string
	}{
		"unknown bot":   {bot: "nobody", admin: testAdminToken, want: `no bot user named "nobody"`},
		"bad admin":     {bot: "claude", admin: "wrong", want: "401"},
		"empty token":   {bot: "claude", admin: testAdminToken, reply: `{"id":99}`, want: "no token"},
		"invalid reply": {bot: "claude", admin: testAdminToken, reply: `not json`, want: "create token"},
	} {
		t.Run(name, func(t *testing.T) {
			f, url := startFakeGitLab(t)
			if tc.reply != "" {
				f.createReply = tc.reply
			}
			c := makeClient(t, url, tc.admin, tc.bot)
			_, err := c.CreateProjectToken(context.Background(), "n", 7)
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
	if err := makeClient(t, url, testAdminToken, "claude").RevokeToken(context.Background(), 99); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if !slices.Equal(f.revoked, []string{"99"}) {
		t.Errorf("revoked = %v, want [99]", f.revoked)
	}

	err := makeClient(t, url, "wrong", "claude").RevokeToken(context.Background(), 99)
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
