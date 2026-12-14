package gitlabadmin

import (
	"testing"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

const testSHA = "da1560886d4f094c3e6c9ef40349f7d38b5d27d7"

// botMR is an open merge request of the bot's in project 7, at testSHA.
var botMR = fakeMR{
	iid: 42, state: "opened", author: "claude", sha: testSHA,
	sourceBranch: "claude/fix", targetBranch: "main", sourceProject: 7, targetProject: 7,
}

// makePipelineEvent returns a failed pipeline event in project 7. mrIID 0
// makes it a branch pipeline on ref; otherwise an MR pipeline of that IID.
func makePipelineEvent(mrIID int64, ref, sha string) *gitlab.PipelineEvent {
	ev := &gitlab.PipelineEvent{
		User:    &gitlab.EventUser{Username: "claude"},
		Project: gitlab.PipelineEventProject{ID: 7, PathWithNamespace: "grp/proj"},
	}
	ev.ObjectAttributes.Ref = ref
	ev.ObjectAttributes.SHA = sha
	ev.ObjectAttributes.Status = "failed"
	ev.MergeRequest.IID = mrIID

	return ev
}

func TestResolvePipelineMRMRPipeline(t *testing.T) {
	f, url := startFakeGitLab(t)
	f.mergeRequests = map[int64]fakeMR{42: botMR}
	c := makeClient(t, url, testAdminToken, "claude")

	mr, err := c.ResolvePipelineMR(t.Context(), 7, makePipelineEvent(42, "claude/fix", testSHA))
	if err != nil {
		t.Fatalf("ResolvePipelineMR: %v", err)
	}

	want := &PipelineMR{
		ProjectID: 7, IID: 42, ProjectPath: "grp/proj",
		SourceBranch: "claude/fix", TargetBranch: "main", HeadSHA: testSHA,
	}
	if *mr != *want {
		t.Errorf("ResolvePipelineMR = %+v, want %+v", mr, want)
	}
}

func TestResolvePipelineMRBranchPipeline(t *testing.T) {
	f, url := startFakeGitLab(t)
	f.mergeRequests = map[int64]fakeMR{42: botMR}
	c := makeClient(t, url, testAdminToken, "claude")

	// IID 0: no merge_request in the event; look it up by the source branch.
	mr, err := c.ResolvePipelineMR(t.Context(), 7, makePipelineEvent(0, "claude/fix", testSHA))
	if err != nil {
		t.Fatalf("ResolvePipelineMR: %v", err)
	}

	if mr.IID != 42 {
		t.Errorf("ResolvePipelineMR IID = %d, want 42", mr.IID)
	}
}

func TestResolvePipelineMRRejects(t *testing.T) {
	tests := []struct {
		name string
		mrs  map[int64]fakeMR
		ev   *gitlab.PipelineEvent
	}{
		{"human author", map[int64]fakeMR{42: withMR(botMR, func(m *fakeMR) { m.author = "alice" })}, makePipelineEvent(42, "claude/fix", testSHA)},
		{"closed", map[int64]fakeMR{42: withMR(botMR, func(m *fakeMR) { m.state = "merged" })}, makePipelineEvent(42, "claude/fix", testSHA)},
		{"old commit", map[int64]fakeMR{42: botMR}, makePipelineEvent(42, "claude/fix", "other-sha")},
		{"fork", map[int64]fakeMR{42: withMR(botMR, func(m *fakeMR) { m.sourceProject = 99 })}, makePipelineEvent(42, "claude/fix", testSHA)},
		{"no merge request for branch", map[int64]fakeMR{}, makePipelineEvent(0, "claude/fix", testSHA)},
		{"unknown merge request", map[int64]fakeMR{}, makePipelineEvent(42, "claude/fix", testSHA)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := startFakeGitLab(t)
			f.mergeRequests = tt.mrs
			c := makeClient(t, url, testAdminToken, "claude")

			mr, err := c.ResolvePipelineMR(t.Context(), 7, tt.ev)
			if err == nil {
				t.Errorf("ResolvePipelineMR = %+v, want an error", mr)
			}
		})
	}
}

// withMR returns a copy of m with fn applied.
func withMR(m fakeMR, fn func(*fakeMR)) fakeMR {
	fn(&m)
	return m
}

func TestCommentOnMergeRequest(t *testing.T) {
	f, url := startFakeGitLab(t)
	f.mergeRequests = map[int64]fakeMR{42: botMR}
	c := makeClient(t, url, testAdminToken, "claude")

	if err := c.CommentOnMergeRequest(t.Context(), 7, 42, "please take over"); err != nil {
		t.Fatalf("CommentOnMergeRequest: %v", err)
	}

	if len(f.notes) != 1 || f.notes[0] != "please take over" {
		t.Errorf("notes = %v, want [please take over]", f.notes)
	}
}
