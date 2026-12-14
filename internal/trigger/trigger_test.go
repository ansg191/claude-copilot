package trigger

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/job"
)

const bot = "claude"

func parseFixture(t *testing.T, kind gitlab.EventType, name string) any {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}

	event, err := gitlab.ParseWebhook(kind, data)
	if err != nil {
		t.Fatalf("ParseWebhook(%s): %v", name, err)
	}

	return event
}

func TestDetectJob(t *testing.T) {
	const path = "gitlabhq/gitlab-test"

	tests := []struct {
		name    string
		kind    gitlab.EventType
		fixture string
		wantOK  bool
		wantJob job.Job
		wantMsg job.Message
	}{
		{
			name: "issue note mention", kind: gitlab.EventTypeNote, fixture: "issue_note_mention", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: path, Ref: "main",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "@claude please look into this",
				NoteID: 1244, DiscussionID: "f3d1b8e0c4a7d9e2b5a6c1d0e8f7a9b3c2d1e0f4",
			},
		},
		{
			name: "issue note mention mid-line, different case", kind: gitlab.EventTypeNote, fixture: "issue_note_mention_midline", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: path, Ref: "main",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "Hey @Claude, can you take a look?\nThanks.",
				NoteID: 1244, DiscussionID: "f3d1b8e0c4a7d9e2b5a6c1d0e8f7a9b3c2d1e0f4",
			},
		},
		{
			name: "issue note mention, empty action", kind: gitlab.EventTypeNote, fixture: "issue_note_mention_no_action", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: path, Ref: "main",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "@claude please look into this",
				NoteID: 1244, DiscussionID: "f3d1b8e0c4a7d9e2b5a6c1d0e8f7a9b3c2d1e0f4",
			},
		},
		{
			name: "merge request note mention, empty action", kind: gitlab.EventTypeNote, fixture: "mr_note_mention_no_action", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 1},
				ProjectPath: path, Ref: "refs/merge-requests/1/head",
				SourceBranch: "markdown", TargetBranch: "develop",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "@claude: fix the failing test",
				NoteID: 1244, DiscussionID: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
			},
		},
		{
			name: "merge request note mention", kind: gitlab.EventTypeNote, fixture: "mr_note_mention", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 1},
				ProjectPath: path, Ref: "refs/merge-requests/1/head",
				SourceBranch: "markdown", TargetBranch: "develop",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "@claude: fix the failing test",
				NoteID: 1244, DiscussionID: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
			},
		},
		{
			name: "merge request diff note mention", kind: gitlab.EventTypeNote, fixture: "mr_diff_note_mention", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 1},
				ProjectPath: path, Ref: "refs/merge-requests/1/head",
				SourceBranch: "markdown", TargetBranch: "develop",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "@claude What string does this line assign?",
				NoteID: 1244, DiscussionID: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
				DiffLine: &job.DiffLine{OldPath: new("names.py"), NewPath: new("names.py"), NewLine: new(int64(2))},
			},
		},
		{
			name: "issue assigned", kind: gitlab.EventTypeIssue, fixture: "issue_assigned", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetIssue, IID: 23},
				ProjectPath: path, Ref: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonAssigned, Author: "alice"},
		},
		{
			name: "merge request review requested", kind: gitlab.EventTypeMergeRequest, fixture: "mr_review_requested", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetMergeRequest, IID: 42},
				ProjectPath: path, Ref: "refs/merge-requests/42/head",
				SourceBranch: "ms-viewport", TargetBranch: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonReviewRequested, Author: "alice"},
		},
		{
			name: "issue opened with bot assigned", kind: gitlab.EventTypeIssue, fixture: "issue_open_assigned", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetIssue, IID: 23},
				ProjectPath: path, Ref: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonAssigned, Author: "alice"},
		},
		{
			name: "merge request opened with bot reviewer", kind: gitlab.EventTypeMergeRequest, fixture: "mr_open_reviewer", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetMergeRequest, IID: 42},
				ProjectPath: path, Ref: "refs/merge-requests/42/head",
				SourceBranch: "ms-viewport", TargetBranch: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonReviewRequested, Author: "alice"},
		},
		{
			// The project is the target; the fork's facts must not leak in,
			// and the job is marked so it never pushes ms-viewport here.
			name: "fork merge request review requested", kind: gitlab.EventTypeMergeRequest, fixture: "mr_review_requested_fork", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetMergeRequest, IID: 42},
				ProjectPath: path, Ref: "refs/merge-requests/42/head",
				SourceBranch: "ms-viewport", TargetBranch: "main", FromFork: true,
			},
			wantMsg: job.Message{Reason: job.ReasonReviewRequested, Author: "alice"},
		},
		{
			name: "merge request pipeline failed", kind: gitlab.EventTypePipeline, fixture: "pipeline_failed", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetMergeRequest, IID: 42},
				ProjectPath: path,
			},
			wantMsg: job.Message{Reason: job.ReasonPipelineFailed, Author: "claude", PipelineID: 77},
		},
		{
			name: "branch pipeline failed", kind: gitlab.EventTypePipeline, fixture: "pipeline_failed_branch", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetMergeRequest, IID: 0},
				ProjectPath: path,
			},
			wantMsg: job.Message{Reason: job.ReasonPipelineFailed, Author: "claude", PipelineID: 79},
		},
		{name: "issue opened with other assignee", kind: gitlab.EventTypeIssue, fixture: "issue_open_other_assignee"},
		{name: "merge request review requested but merged", kind: gitlab.EventTypeMergeRequest, fixture: "mr_review_requested_merged"},
		{name: "pipeline succeeded", kind: gitlab.EventTypePipeline, fixture: "pipeline_success"},
		{name: "pipeline failed by someone else", kind: gitlab.EventTypePipeline, fixture: "pipeline_failed_human"},
		{name: "system note with mention", kind: gitlab.EventTypeNote, fixture: "issue_note_system"},
		{name: "issue note edit with mention", kind: gitlab.EventTypeNote, fixture: "issue_note_mention_update"},
		{name: "merge request note edit with mention", kind: gitlab.EventTypeNote, fixture: "mr_note_mention_update"},
		{name: "issue note without mention", kind: gitlab.EventTypeNote, fixture: "issue_note_no_mention"},
		{name: "issue note partial-word mention", kind: gitlab.EventTypeNote, fixture: "issue_note_partial_mention"},
		{name: "issue note authored by bot", kind: gitlab.EventTypeNote, fixture: "issue_note_self"},
		{name: "merge request note without mention", kind: gitlab.EventTypeNote, fixture: "mr_note_no_mention"},
		{name: "commit note with mention", kind: gitlab.EventTypeNote, fixture: "commit_note_mention"},
		{name: "issue already assigned", kind: gitlab.EventTypeIssue, fixture: "issue_already_assigned"},
		{name: "issue assigned to someone else", kind: gitlab.EventTypeIssue, fixture: "issue_assigned_other"},
		{name: "issue assigned by bot to itself", kind: gitlab.EventTypeIssue, fixture: "issue_assigned_self"},
		{name: "merge request reviewer already requested", kind: gitlab.EventTypeMergeRequest, fixture: "mr_review_already"},
		{name: "merge request reviewer other user", kind: gitlab.EventTypeMergeRequest, fixture: "mr_review_other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := parseFixture(t, tt.kind, tt.fixture)

			gotJob, gotMsg, ok := DetectJob(event, bot)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}

			if gotJob != tt.wantJob {
				t.Errorf("job = %+v, want %+v", gotJob, tt.wantJob)
			}

			if !reflect.DeepEqual(gotMsg, tt.wantMsg) {
				t.Errorf("message = %+v (diff line %+v), want %+v (diff line %+v)", gotMsg, gotMsg.DiffLine, tt.wantMsg, tt.wantMsg.DiffLine)
			}
		})
	}
}

func TestDetectJobIgnoresOtherEvents(t *testing.T) {
	for name, event := range map[string]any{
		"nil":          nil,
		"string":       "hello",
		"push event":   &gitlab.PushEvent{},
		"job event":    &gitlab.JobEvent{},
		"commit note":  &gitlab.CommitCommentEvent{},
		"snippet note": &gitlab.SnippetCommentEvent{},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, ok := DetectJob(event, bot); ok {
				t.Error("ok = true, want false")
			}
		})
	}
}

func TestDetectJobBotNameCase(t *testing.T) {
	event := parseFixture(t, gitlab.EventTypeNote, "issue_note_mention")
	if _, _, ok := DetectJob(event, "Claude"); !ok {
		t.Error("mention of @claude should match bot Claude")
	}

	event = parseFixture(t, gitlab.EventTypeNote, "issue_note_self")
	if _, _, ok := DetectJob(event, "CLAUDE"); ok {
		t.Error("self-authored check should be case-insensitive")
	}
}

func TestMatchMention(t *testing.T) {
	tests := []struct {
		name string
		note string
		want bool
	}{
		{"start of note", "@claude do it", true},
		{"only mention", "@claude", true},
		{"upper case", "@CLAUDE do it", true},
		{"colon separator", "@claude: do it", true},
		{"comma separator", "@claude, do it", true},
		{"trailing period", "thanks @claude.", true},
		{"period then text", "@claude. do it", true},
		{"trailing hyphen", "@claude- do it", true},
		{"trailing hyphen at end", "ping @claude-", true},
		{"trailing dots", "@claude... do it", true},
		{"mid-sentence question", "Can @claude fix it?", true},
		{"after newline", "hi\n@claude fix", true},
		{"in parentheses", "(@claude) fix", true},
		{"longer username", "@claudebot do it", false},
		{"username with dot suffix", "@claude.bot do it", false},
		{"username with hyphen suffix", "@claude-bot do it", false},
		{"hyphen then username char", "@claude-x do it", false},
		{"dot then username char at end", "hi @claude.x", false},
		{"username with digit suffix", "@claude2 do it", false},
		{"email address", "mail me: dev@claude.example", false},
		{"prefixed username", "x@claude do it", false},
		{"double at", "@@claude do it", false},
		{"no at sign", "claude do it", false},
		{"partial then real", "@claudebot and @claude fix it", true},
		{"empty note", "", false},
		{"non-ascii text", "İ @claude hi", true},
		{"inline code", "run `@claude fix` please", false},
		{"inline code then real", "`@claude` and @claude", true},
		{"double-backtick span", "use ``a ` @claude`` here", false},
		{"unclosed backtick is literal", "a ` @claude fix", true},
		{"fenced block", "see:\n```\n@claude fix\n```\ndone", false},
		{"fenced block with language", "```sh\n@claude fix\n```", false},
		{"tilde fence", "~~~\n@claude fix\n~~~", false},
		{"mention after fenced block", "```\ncode\n```\n@claude fix", true},
		{"long fence wrapping short fence", "````\n```\n@claude\n````", false},
		{"info string does not close fence", "```\n```go\n@claude\n```", false},
		{"short run does not close long fence", "````\n```\n@claude", false},
		{"mention after long fence closes", "````\n```\n````\n@claude", true},
		{"tab-indented fence", "\t```\n@claude fix\n\t```", false},
		{"tab-indented quote", "\t> @claude fix", false},
		{"unclosed fence masks rest", "```\n@claude fix", false},
		{"quote reply", "> @claude fix it\nthanks", false},
		{"indented quote reply", "  > @claude fix it", false},
		{"quote then real mention", "> @claude old\n@claude new", true},
		{"mention before quote char mid-line", "a > @claude fix", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchMention(tt.note, "claude"); got != tt.want {
				t.Errorf("matchMention(%q) = %v, want %v", tt.note, got, tt.want)
			}
		})
	}
}

func TestMatchMentionEmptyBot(t *testing.T) {
	if matchMention("@ hi", "") {
		t.Error("empty bot username must never match")
	}
}

func TestDetectJobGuards(t *testing.T) {
	t.Run("empty bot username", func(t *testing.T) {
		event := parseFixture(t, gitlab.EventTypeNote, "issue_note_mention")
		if _, _, ok := DetectJob(event, ""); ok {
			t.Error("ok = true, want false")
		}
	})
	t.Run("nil user", func(t *testing.T) {
		for name, event := range map[string]any{
			"issue note": &gitlab.IssueCommentEvent{ObjectAttributes: gitlab.IssueCommentEventObjectAttributes{Note: "@claude hi"}},
			"mr note":    &gitlab.MergeCommentEvent{ObjectAttributes: gitlab.MergeCommentEventObjectAttributes{Note: "@claude hi"}},
			"issue":      &gitlab.IssueEvent{},
			"mr":         &gitlab.MergeEvent{},
		} {
			if _, _, ok := DetectJob(event, bot); ok {
				t.Errorf("%s: ok = true, want false", name)
			}
		}
	})
}
