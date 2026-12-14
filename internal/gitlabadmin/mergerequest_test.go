package gitlabadmin

import (
	"slices"
	"strings"
	"testing"
)

func TestGetMergeRequest(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")

	mr, err := c.GetMergeRequest(t.Context(), 7, 3)
	if err != nil {
		t.Fatalf("GetMergeRequest: %v", err)
	}

	if mr.IID != 3 || mr.SHA != "abc" || mr.HeadPipeline == nil || mr.HeadPipeline.ID != 77 {
		t.Errorf("GetMergeRequest = iid %d, sha %q, head pipeline %+v; want 3, abc, 77", mr.IID, mr.SHA, mr.HeadPipeline)
	}
}

func TestGetMergeRequestMissing(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")

	_, err := c.GetMergeRequest(t.Context(), 7, 404)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("GetMergeRequest of a missing merge request: err = %v, want a 404 error", err)
	}
}

func TestListBotMergeRequests(t *testing.T) {
	_, url := startFakeGitLab(t)
	c := makeClient(t, url, testAdminToken, "claude")

	got, err := c.ListBotMergeRequests(t.Context(), 7, "fix")
	if err != nil {
		t.Fatalf("ListBotMergeRequests: %v", err)
	}

	if want := []int64{3, 4}; !slices.Equal(got, want) {
		t.Errorf("ListBotMergeRequests = %v, want %v", got, want)
	}

	got, err = c.ListBotMergeRequests(t.Context(), 7, "other")
	if err != nil || len(got) != 0 {
		t.Errorf("ListBotMergeRequests of a branch with none = %v, %v; want none and no error", got, err)
	}
}
