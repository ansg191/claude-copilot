package gitlabadmin

import (
	"context"
	"strings"
	"testing"
)

func TestGetCloneURL(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")
	got, err := c.GetCloneURL(context.Background(), 7)
	if err != nil {
		t.Fatalf("GetCloneURL: %v", err)
	}
	if want := "https://gitlab.example.com/p7.git"; got != want {
		t.Errorf("GetCloneURL = %q, want %q", got, want)
	}
}

func TestGetCloneURLNoProject(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")
	_, err := c.GetCloneURL(context.Background(), 404)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("GetCloneURL of a missing project: err = %v, want a 404 error", err)
	}
}
