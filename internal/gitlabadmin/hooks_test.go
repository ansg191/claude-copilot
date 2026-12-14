package gitlabadmin

import (
	"context"
	"slices"
	"testing"
)

const testHookURL = "https://copilot.example.com/project-hook"

func TestHasBotAccess(t *testing.T) {
	_, url := startFakeGitLab(t)
	// In project 7, alice is a Developer, bob a Reporter and dave nothing.
	for bot, want := range map[string]bool{"alice": true, "bob": false, "dave": false} {
		c := makeClient(t, url, testAdminToken, bot)
		got, err := c.HasBotAccess(context.Background(), 7)
		if err != nil {
			t.Errorf("HasBotAccess as %s: %v", bot, err)
		}
		if got != want {
			t.Errorf("HasBotAccess as %s = %t, want %t", bot, got, want)
		}
	}
}

func TestListBotProjects(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")
	got, err := c.ListBotProjects(context.Background())
	if err != nil {
		t.Fatalf("ListBotProjects: %v", err)
	}
	if want := []int64{7, 8}; !slices.Equal(got, want) {
		t.Errorf("ListBotProjects = %v, want %v", got, want)
	}
}

func TestListBotProjectsNoBot(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "nobody")
	if _, err := c.ListBotProjects(context.Background()); err == nil {
		t.Error("ListBotProjects without a bot user: no error, want one")
	}
}

func TestListGroupProjects(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")
	got, err := c.ListGroupProjects(context.Background(), 3)
	if err != nil {
		t.Fatalf("ListGroupProjects: %v", err)
	}
	if want := []int64{7, 9}; !slices.Equal(got, want) {
		t.Errorf("ListGroupProjects = %v, want %v", got, want)
	}

	got, err = c.ListGroupProjects(context.Background(), 404)
	if err != nil || len(got) != 0 {
		t.Errorf("ListGroupProjects of a missing group = %v, %v; want none and no error", got, err)
	}
}

func TestSaveProjectHookAdds(t *testing.T) {
	f, url := startFakeGitLab(t)
	f.hooks = []fakeHook{{id: 50, url: "https://other.example.com/"}}
	f.nextHookID = 50
	c := makeClient(t, url, testAdminToken, "claude")

	if err := c.SaveProjectHook(context.Background(), 7, testHookURL, "whsec_new"); err != nil {
		t.Fatalf("SaveProjectHook: %v", err)
	}
	if len(f.hooks) != 2 {
		t.Fatalf("project has %d webhooks, want 2: someone else's and ours", len(f.hooks))
	}
	checkHookBody(t, f.hooks[1].body, "whsec_new")
}

func TestSaveProjectHookUpdatesAndDedups(t *testing.T) {
	f, url := startFakeGitLab(t)
	f.hooks = []fakeHook{
		{id: 50, url: "https://other.example.com/"},
		{id: 51, url: testHookURL},
		{id: 52, url: testHookURL},
	}
	c := makeClient(t, url, testAdminToken, "claude")

	if err := c.SaveProjectHook(context.Background(), 7, testHookURL, "whsec_new"); err != nil {
		t.Fatalf("SaveProjectHook: %v", err)
	}
	var ids []int64
	for _, h := range f.hooks {
		ids = append(ids, h.id)
	}
	if want := []int64{50, 51}; !slices.Equal(ids, want) {
		t.Fatalf("webhooks %v, want %v", ids, want)
	}
	checkHookBody(t, f.hooks[1].body, "whsec_new")
}

// checkHookBody checks that a request that added or changed our webhook
// sets its URL, signing token and events.
func checkHookBody(t *testing.T, body map[string]any, signingToken string) {
	t.Helper()
	want := map[string]any{
		"url":                        testHookURL,
		"signing_token":              signingToken,
		"push_events":                false,
		"issues_events":              true,
		"confidential_issues_events": true,
		"note_events":                true,
		"confidential_note_events":   true,
		"merge_requests_events":      true,
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("webhook %s = %v, want %v", k, body[k], v)
		}
	}
}

func TestRemoveProjectHooks(t *testing.T) {
	f, url := startFakeGitLab(t)
	f.hooks = []fakeHook{
		{id: 50, url: "https://other.example.com/"},
		{id: 51, url: testHookURL},
		{id: 52, url: testHookURL},
	}
	c := makeClient(t, url, testAdminToken, "claude")

	if err := c.RemoveProjectHooks(context.Background(), 7, testHookURL); err != nil {
		t.Fatalf("RemoveProjectHooks: %v", err)
	}
	if len(f.hooks) != 1 || f.hooks[0].id != 50 {
		t.Errorf("webhooks %+v, want only someone else's (50)", f.hooks)
	}
}

func TestRemoveProjectHooksNoProject(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")
	if err := c.RemoveProjectHooks(context.Background(), 404, testHookURL); err != nil {
		t.Errorf("RemoveProjectHooks of a missing project: %v, want no error", err)
	}
}
