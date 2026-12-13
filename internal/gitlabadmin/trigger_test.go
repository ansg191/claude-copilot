package gitlabadmin

import (
	"context"
	"strings"
	"testing"
)

func TestCanTrigger(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")
	for username, want := range map[string]bool{
		"alice":  true,  // Developer
		"bob":    false, // Reporter
		"carol":  false, // Maintainer, but blocked
		"dave":   false, // not a member
		"nobody": false, // no such user
	} {
		got, err := c.CanTrigger(context.Background(), 7, username)
		if err != nil {
			t.Errorf("CanTrigger(%s): %v", username, err)
		}
		if got != want {
			t.Errorf("CanTrigger(%s) = %t, want %t", username, got, want)
		}
	}
}

func TestCanTriggerError(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, "wrong", "claude")
	ok, err := c.CanTrigger(context.Background(), 7, "alice")
	if ok || err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("CanTrigger with a bad admin token = %t, %v; want false and a 401 error", ok, err)
	}
}
