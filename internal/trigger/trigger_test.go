package trigger

import (
	"os"
	"path/filepath"
	"testing"

	gitlab "gitlab.com/gitlab-org/api/client-go"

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
	const (
		cloneURL = "http://example.com/gitlabhq/gitlab-test.git"
		path     = "gitlabhq/gitlab-test"
	)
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
				ProjectPath: path, CloneURL: cloneURL, Ref: "main",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "please look into this",
				NoteID: 1244, DiscussionID: "f3d1b8e0c4a7d9e2b5a6c1d0e8f7a9b3c2d1e0f4",
			},
		},
		{
			name: "issue note mention mid-line, different case", kind: gitlab.EventTypeNote, fixture: "issue_note_mention_midline", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: path, CloneURL: cloneURL, Ref: "main",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "can you take a look?\nThanks.",
				NoteID: 1244, DiscussionID: "f3d1b8e0c4a7d9e2b5a6c1d0e8f7a9b3c2d1e0f4",
			},
		},
		{
			name: "issue note mention, empty action", kind: gitlab.EventTypeNote, fixture: "issue_note_mention_no_action", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetIssue, IID: 17},
				ProjectPath: path, CloneURL: cloneURL, Ref: "main",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "please look into this",
				NoteID: 1244, DiscussionID: "f3d1b8e0c4a7d9e2b5a6c1d0e8f7a9b3c2d1e0f4",
			},
		},
		{
			name: "merge request note mention, empty action", kind: gitlab.EventTypeNote, fixture: "mr_note_mention_no_action", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 1},
				ProjectPath: path, CloneURL: cloneURL, Ref: "refs/merge-requests/1/head",
				SourceBranch: "markdown", TargetBranch: "develop",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "fix the failing test",
				NoteID: 1244, DiscussionID: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
			},
		},
		{
			name: "merge request note mention", kind: gitlab.EventTypeNote, fixture: "mr_note_mention", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 5, Kind: job.TargetMergeRequest, IID: 1},
				ProjectPath: path, CloneURL: cloneURL, Ref: "refs/merge-requests/1/head",
				SourceBranch: "markdown", TargetBranch: "develop",
			},
			wantMsg: job.Message{
				Reason: job.ReasonMention, Author: "alice", Body: "fix the failing test",
				NoteID: 1244, DiscussionID: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
			},
		},
		{
			name: "issue assigned", kind: gitlab.EventTypeIssue, fixture: "issue_assigned", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetIssue, IID: 23},
				ProjectPath: path, CloneURL: cloneURL, Ref: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonAssigned, Author: "alice"},
		},
		{
			name: "merge request review requested", kind: gitlab.EventTypeMergeRequest, fixture: "mr_review_requested", wantOK: true,
			wantJob: job.Job{
				Target:      job.Target{ProjectID: 1, Kind: job.TargetMergeRequest, IID: 42},
				ProjectPath: path, CloneURL: cloneURL, Ref: "refs/merge-requests/42/head",
				SourceBranch: "ms-viewport", TargetBranch: "main",
			},
			wantMsg: job.Message{Reason: job.ReasonReviewRequested, Author: "alice"},
		},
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
			if gotMsg != tt.wantMsg {
				t.Errorf("message = %+v, want %+v", gotMsg, tt.wantMsg)
			}
		})
	}
}

func TestDetectJobIgnoresOtherEvents(t *testing.T) {
	for name, event := range map[string]any{
		"nil":          nil,
		"string":       "hello",
		"push event":   &gitlab.PushEvent{},
		"pipeline":     &gitlab.PipelineEvent{},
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
		name     string
		note     string
		wantBody string
		wantOK   bool
	}{
		{"start of note", "@claude do it", "do it", true},
		{"only mention", "@claude", "", true},
		{"upper case", "@CLAUDE do it", "do it", true},
		{"colon separator", "@claude: do it", "do it", true},
		{"comma separator", "@claude, do it", "do it", true},
		{"trailing period", "thanks @claude.", "", true},
		{"trailing hyphen", "@claude- do it", "do it", true},
		{"trailing hyphen at end", "ping @claude-", "", true},
		{"trailing dots", "@claude... do it", "do it", true},
		{"hyphen then username char", "@claude-x do it", "", false},
		{"dot then username char at end", "hi @claude.x", "", false},
		{"period then text", "@claude. do it", "do it", true},
		{"mid-sentence", "Please @claude fix this", "fix this", true},
		{"after newline", "hi\n@claude fix", "fix", true},
		{"in parentheses", "(@claude) fix", ") fix", true},
		{"body keeps leading dot after space", "@claude .gitignore is wrong", ".gitignore is wrong", true},
		{"longer username", "@claudebot do it", "", false},
		{"username with dot suffix", "@claude.bot do it", "", false},
		{"username with hyphen suffix", "@claude-bot do it", "", false},
		{"username with digit suffix", "@claude2 do it", "", false},
		{"email address", "mail me: dev@claude.example", "", false},
		{"prefixed username", "x@claude do it", "", false},
		{"double at", "@@claude do it", "", false},
		{"no at sign", "claude do it", "", false},
		{"partial then real", "@claudebot and @claude fix it", "fix it", true},
		{"empty note", "", "", false},
		{"non-ascii text", "İ @claude hi", "hi", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, ok := matchMention(tt.note, "claude")
			if ok != tt.wantOK || body != tt.wantBody {
				t.Errorf("matchMention(%q) = (%q, %v), want (%q, %v)", tt.note, body, ok, tt.wantBody, tt.wantOK)
			}
		})
	}
}

func TestMatchMentionEmptyBot(t *testing.T) {
	if _, ok := matchMention("@ hi", ""); ok {
		t.Error("empty bot username must never match")
	}
}
