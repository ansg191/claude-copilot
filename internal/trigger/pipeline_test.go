package trigger

import (
	"reflect"
	"testing"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/job"
)

const failedSHA = "bcbb5ec396a2c0f828686f14fac9b80b780504f2"

// parsePipeline parses a pipeline event fixture.
func parsePipeline(t *testing.T, name string) *gitlab.PipelineEvent {
	t.Helper()

	return parseFixture(t, gitlab.EventTypePipeline, name).(*gitlab.PipelineEvent)
}

func TestDetectFailedPipeline(t *testing.T) {
	got, ok := DetectFailedPipeline(parsePipeline(t, "pipeline_failed_mr"))
	want := FailedPipeline{
		ProjectID: 5, ProjectPath: "gitlabhq/gitlab-test", PipelineID: 31,
		SHA: failedSHA, Ref: "refs/merge-requests/12/head", MergeRequestIID: 12,
	}

	if !ok || got != want {
		t.Errorf("merge request pipeline: DetectFailedPipeline = %+v, %v; want %+v, true", got, ok, want)
	}

	got, ok = DetectFailedPipeline(parsePipeline(t, "pipeline_failed_branch"))
	want = FailedPipeline{
		ProjectID: 5, ProjectPath: "gitlabhq/gitlab-test", PipelineID: 32,
		SHA: failedSHA, Ref: "fix-greeting",
	}

	if !ok || got != want {
		t.Errorf("branch pipeline: DetectFailedPipeline = %+v, %v; want %+v, true", got, ok, want)
	}
}

func TestDetectFailedPipelineIgnores(t *testing.T) {
	tests := map[string]func(e *gitlab.PipelineEvent){
		"running":    func(e *gitlab.PipelineEvent) { e.ObjectAttributes.Status = "running" },
		"success":    func(e *gitlab.PipelineEvent) { e.ObjectAttributes.Status = "success" },
		"canceled":   func(e *gitlab.PipelineEvent) { e.ObjectAttributes.Status = "canceled" },
		"tag":        func(e *gitlab.PipelineEvent) { e.ObjectAttributes.Tag = true },
		"no project": func(e *gitlab.PipelineEvent) { e.Project.ID = 0 },
		"no ref":     func(e *gitlab.PipelineEvent) { e.ObjectAttributes.Ref = "" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			e := parsePipeline(t, "pipeline_failed_branch")
			change(e)

			if p, ok := DetectFailedPipeline(e); ok {
				t.Errorf("DetectFailedPipeline = %+v, true; want false", p)
			}
		})
	}

	for name, event := range map[string]any{
		"nil":        nil,
		"note":       &gitlab.MergeCommentEvent{},
		"merge":      &gitlab.MergeEvent{},
		"push event": &gitlab.PushEvent{},
	} {
		if _, ok := DetectFailedPipeline(event); ok {
			t.Errorf("%s: ok = true, want false", name)
		}
	}
}

// makeBotMR returns merge request 12 of project 5, opened by the bot from
// fix-greeting, with failedSHA at its head and alice assigned.
func makeBotMR() *gitlab.MergeRequest {
	return &gitlab.MergeRequest{
		IID:             12,
		State:           "opened",
		Author:          &gitlab.BasicUser{Username: "claude"},
		Assignees:       []*gitlab.BasicUser{{Username: "alice"}},
		SourceBranch:    "fix-greeting",
		TargetBranch:    "main",
		SourceProjectID: 5,
		TargetProjectID: 5,
		SHA:             failedSHA,
	}
}

func TestDetectPipelineJob(t *testing.T) {
	wantJob := job.Job{
		Target:       job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 12},
		ProjectPath:  "gitlabhq/gitlab-test",
		Ref:          "refs/merge-requests/12/head",
		SourceBranch: "fix-greeting",
		TargetBranch: "main",
	}

	for _, fixture := range []string{"pipeline_failed_mr", "pipeline_failed_branch"} {
		t.Run(fixture, func(t *testing.T) {
			p, _ := DetectFailedPipeline(parsePipeline(t, fixture))

			j, m, ok := DetectPipelineJob(p, makeBotMR(), bot)
			if !ok {
				t.Fatal("ok = false, want true")
			}

			if !reflect.DeepEqual(j, wantJob) {
				t.Errorf("job = %+v, want %+v", j, wantJob)
			}

			wantMsg := job.Message{Reason: job.ReasonPipelineFailed, Author: "alice", Pipeline: &job.Pipeline{ID: p.PipelineID}}
			if !reflect.DeepEqual(m, wantMsg) {
				t.Errorf("message = %+v (pipeline %+v), want %+v (pipeline %+v)", m, m.Pipeline, wantMsg, wantMsg.Pipeline)
			}
		})
	}
}

func TestDetectPipelineJobAssignee(t *testing.T) {
	p, _ := DetectFailedPipeline(parsePipeline(t, "pipeline_failed_mr"))
	mr := makeBotMR()
	mr.Assignees = []*gitlab.BasicUser{{Username: "Claude"}, {Username: "bob"}, {Username: "alice"}}

	_, m, ok := DetectPipelineJob(p, mr, bot)
	if !ok || m.Author != "bob" {
		t.Errorf("author = %q, %v; want bob, the first assignee that is not the bot", m.Author, ok)
	}
}

func TestDetectPipelineJobIgnores(t *testing.T) {
	tests := map[string]func(mr *gitlab.MergeRequest){
		"opened by a person":  func(mr *gitlab.MergeRequest) { mr.Author.Username = "alice" },
		"no author":           func(mr *gitlab.MergeRequest) { mr.Author = nil },
		"merged":              func(mr *gitlab.MergeRequest) { mr.State = "merged" },
		"closed":              func(mr *gitlab.MergeRequest) { mr.State = "closed" },
		"from a fork":         func(mr *gitlab.MergeRequest) { mr.SourceProjectID = 9 },
		"no source project":   func(mr *gitlab.MergeRequest) { mr.SourceProjectID = 0 },
		"in another project":  func(mr *gitlab.MergeRequest) { mr.SourceProjectID, mr.TargetProjectID = 9, 9 },
		"older commit":        func(mr *gitlab.MergeRequest) { mr.SHA = "0000000000000000000000000000000000000000" },
		"no assignee":         func(mr *gitlab.MergeRequest) { mr.Assignees = nil },
		"only the bot":        func(mr *gitlab.MergeRequest) { mr.Assignees = []*gitlab.BasicUser{{Username: "claude"}} },
		"other source branch": func(mr *gitlab.MergeRequest) { mr.SourceBranch = "other" },
		"older head pipeline": func(mr *gitlab.MergeRequest) { mr.SHA, mr.HeadPipeline = "", &gitlab.Pipeline{ID: 40} },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			p, _ := DetectFailedPipeline(parsePipeline(t, "pipeline_failed_branch"))
			mr := makeBotMR()
			change(mr)

			if j, _, ok := DetectPipelineJob(p, mr, bot); ok {
				t.Errorf("DetectPipelineJob = %+v, true; want false", j)
			}
		})
	}
}

func TestDetectPipelineJobGuards(t *testing.T) {
	p, _ := DetectFailedPipeline(parsePipeline(t, "pipeline_failed_branch"))

	if _, _, ok := DetectPipelineJob(p, nil, bot); ok {
		t.Error("no merge request: ok = true, want false")
	}

	if _, _, ok := DetectPipelineJob(p, makeBotMR(), ""); ok {
		t.Error("empty bot username: ok = true, want false")
	}
}

// A merged results pipeline runs on a merge commit, not on the merge
// request's head commit, but it is the head pipeline.
func TestDetectPipelineJobHeadPipeline(t *testing.T) {
	p, _ := DetectFailedPipeline(parsePipeline(t, "pipeline_failed_mr"))
	mr := makeBotMR()
	mr.SHA = "1111111111111111111111111111111111111111"
	mr.HeadPipeline = &gitlab.Pipeline{ID: p.PipelineID}

	if _, _, ok := DetectPipelineJob(p, mr, bot); !ok {
		t.Error("ok = false for the head pipeline, want true")
	}
}
