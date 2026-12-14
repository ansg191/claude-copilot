package projecthooks

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ansg191/claude-copilot/internal/storage"
)

const testHookURL = "https://copilot.example.com/project-hook"

// fakeGitLab knows which projects the bot is a Developer in, which projects
// each group has, and which projects have our webhook, with its token.
type fakeGitLab struct {
	botProjects   map[int64]bool
	groupProjects map[int64][]int64
	hooks         map[int64]string // project ID to signing token
	failProject   int64            // HasBotAccess fails for this project
}

func (f *fakeGitLab) HasBotAccess(_ context.Context, projectID int64) (bool, error) {
	if projectID == f.failProject {
		return false, errors.New("gitlab down")
	}
	return f.botProjects[projectID], nil
}

func (f *fakeGitLab) ListBotProjects(context.Context) ([]int64, error) {
	return slices.Sorted(maps.Keys(f.botProjects)), nil
}

func (f *fakeGitLab) ListGroupProjects(_ context.Context, groupID int64) ([]int64, error) {
	return f.groupProjects[groupID], nil
}

func (f *fakeGitLab) SaveProjectHook(_ context.Context, projectID int64, url, signingToken string) error {
	if url != testHookURL {
		return errors.New("wrong URL " + url)
	}
	f.hooks[projectID] = signingToken
	return nil
}

func (f *fakeGitLab) RemoveProjectHooks(_ context.Context, projectID int64, url string) error {
	if url != testHookURL {
		return errors.New("wrong URL " + url)
	}
	delete(f.hooks, projectID)
	return nil
}

// fakeStore keeps tokens in a map, and records which projects were locked.
type fakeStore struct {
	tokens map[int64]string
	locked []int64
}

func (f *fakeStore) RunWithProjectLock(_ context.Context, projectID int64, fn func(tokens storage.WebhookTokens) error) error {
	f.locked = append(f.locked, projectID)
	return fn(f)
}

func (f *fakeStore) FindWebhookToken(_ context.Context, projectID int64) (string, error) {
	token, ok := f.tokens[projectID]
	if !ok {
		return "", storage.ErrNotFound
	}
	return token, nil
}

func (f *fakeStore) SaveWebhookToken(_ context.Context, projectID int64, token string) error {
	f.tokens[projectID] = token
	return nil
}

func (f *fakeStore) DeleteWebhookToken(_ context.Context, projectID int64) error {
	delete(f.tokens, projectID)
	return nil
}

func (f *fakeStore) ListWebhookProjects(context.Context) ([]int64, error) {
	return slices.Sorted(maps.Keys(f.tokens)), nil
}

func makeFakes() (*fakeGitLab, *fakeStore) {
	api := &fakeGitLab{botProjects: map[int64]bool{}, groupProjects: map[int64][]int64{}, hooks: map[int64]string{}}
	store := &fakeStore{tokens: map[int64]string{}}
	return api, store
}

func TestReconcileProjectAddsHook(t *testing.T) {
	api, store := makeFakes()
	api.botProjects[5] = true
	r := NewReconciler(api, store, testHookURL)

	if err := r.ReconcileProject(context.Background(), 5); err != nil {
		t.Fatalf("ReconcileProject: %v", err)
	}
	token := store.tokens[5]
	if !strings.HasPrefix(token, "whsec_") {
		t.Errorf("stored token = %q, want a whsec_ token", token)
	}
	if api.hooks[5] != token {
		t.Errorf("webhook token = %q, want the stored one %q", api.hooks[5], token)
	}
	if !slices.Equal(store.locked, []int64{5}) {
		t.Errorf("locked %v, want [5]", store.locked)
	}
}

// TestReconcileProjectKeepsToken checks that reconciling again keeps the
// project's token, and puts it back on a webhook that lost it.
func TestReconcileProjectKeepsToken(t *testing.T) {
	api, store := makeFakes()
	api.botProjects[5] = true
	store.tokens[5] = "whsec_old"
	api.hooks[5] = "whsec_something_else"
	r := NewReconciler(api, store, testHookURL)

	if err := r.ReconcileProject(context.Background(), 5); err != nil {
		t.Fatalf("ReconcileProject: %v", err)
	}
	if store.tokens[5] != "whsec_old" || api.hooks[5] != "whsec_old" {
		t.Errorf("stored token %q, webhook token %q; want whsec_old for both", store.tokens[5], api.hooks[5])
	}
}

func TestReconcileProjectRemovesHook(t *testing.T) {
	api, store := makeFakes()
	store.tokens[5] = "whsec_old"
	api.hooks[5] = "whsec_old"
	r := NewReconciler(api, store, testHookURL)

	if err := r.ReconcileProject(context.Background(), 5); err != nil {
		t.Fatalf("ReconcileProject: %v", err)
	}
	if _, ok := store.tokens[5]; ok {
		t.Error("token still stored")
	}
	if _, ok := api.hooks[5]; ok {
		t.Error("webhook still there")
	}
}

func TestReconcileProjectError(t *testing.T) {
	api, store := makeFakes()
	api.failProject = 5
	r := NewReconciler(api, store, testHookURL)
	if err := r.ReconcileProject(context.Background(), 5); err == nil {
		t.Error("ReconcileProject: no error, want one")
	}
}

func TestReconcileGroup(t *testing.T) {
	api, store := makeFakes()
	api.groupProjects[9] = []int64{5, 6}
	api.botProjects[5] = true
	store.tokens[6] = "whsec_old" // the bot left the group, so 6 loses its webhook
	api.hooks[6] = "whsec_old"
	api.hooks[7] = "whsec_other_group" // not in the group: left alone
	r := NewReconciler(api, store, testHookURL)

	if err := r.ReconcileGroup(context.Background(), 9); err != nil {
		t.Fatalf("ReconcileGroup: %v", err)
	}
	if got := slices.Sorted(maps.Keys(api.hooks)); !slices.Equal(got, []int64{5, 7}) {
		t.Errorf("projects with webhooks = %v, want [5 7]", got)
	}
}

// TestReconcileAll checks that every project of the bot gets a webhook, and
// every project with a stored token that the bot left loses it.
func TestReconcileAll(t *testing.T) {
	api, store := makeFakes()
	api.botProjects[5] = true
	api.botProjects[6] = true
	store.tokens[6] = "whsec_six"
	api.hooks[6] = "whsec_six"
	store.tokens[7] = "whsec_seven" // the bot left 7
	api.hooks[7] = "whsec_seven"
	r := NewReconciler(api, store, testHookURL)

	if err := r.ReconcileAll(context.Background()); err != nil {
		t.Fatalf("ReconcileAll: %v", err)
	}
	if got := slices.Sorted(maps.Keys(api.hooks)); !slices.Equal(got, []int64{5, 6}) {
		t.Errorf("projects with webhooks = %v, want [5 6]", got)
	}
	if got := slices.Sorted(maps.Keys(store.tokens)); !slices.Equal(got, []int64{5, 6}) {
		t.Errorf("projects with tokens = %v, want [5 6]", got)
	}
	if !slices.Equal(store.locked, []int64{5, 6, 7}) {
		t.Errorf("locked %v, want each project once: [5 6 7]", store.locked)
	}
}

// TestReconcileAllGoesOn checks that one failing project does not stop the
// others.
func TestReconcileAllGoesOn(t *testing.T) {
	api, store := makeFakes()
	api.botProjects[5] = true
	api.botProjects[6] = true
	api.failProject = 5
	r := NewReconciler(api, store, testHookURL)

	if err := r.ReconcileAll(context.Background()); err == nil {
		t.Error("ReconcileAll: no error, want project 5's")
	}
	if _, ok := api.hooks[6]; !ok {
		t.Error("project 6 has no webhook")
	}
}
