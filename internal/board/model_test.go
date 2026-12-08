package board

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSourceAndEventKindValidation(t *testing.T) {
	validSources := []Source{SourceLocal, SourceMarkdown, SourceGitea, SourceGitHub, SourceGitLab}
	for _, s := range validSources {
		if !s.Valid() {
			t.Fatalf("expected source %q to be valid", s)
		}
	}
	if Source("jira").Valid() {
		t.Fatal("expected unknown source to be invalid")
	}

	if SourceLocal.IsRemote() || SourceMarkdown.IsRemote() {
		t.Fatal("local and markdown must not be remote")
	}
	for _, s := range []Source{SourceGitea, SourceGitHub, SourceGitLab} {
		if !s.IsRemote() {
			t.Fatalf("expected %q to be remote", s)
		}
	}

	validEvents := []EventKind{EventLaneEnter, EventItemCreated, EventReviewUpdated, EventComment}
	for _, k := range validEvents {
		if !k.Valid() {
			t.Fatalf("expected event kind %q to be valid", k)
		}
	}
	if EventKind("deleted").Valid() {
		t.Fatal("expected unknown event kind to be invalid")
	}
}

func TestBoardConfigUnmarshalDefaults(t *testing.T) {
	var cfg BoardConfig
	if err := json.Unmarshal([]byte(`{"id":"b1","name":"Main","source":"local"}`), &cfg); err != nil {
		t.Fatalf("unmarshal omitted listen_mentions: %v", err)
	}
	if !cfg.ListenMentions {
		t.Fatal("expected ListenMentions to default to true when omitted")
	}

	var cfgFalse BoardConfig
	if err := json.Unmarshal([]byte(`{"id":"b2","name":"Quiet","source":"local","listen_mentions":false}`), &cfgFalse); err != nil {
		t.Fatalf("unmarshal explicit false: %v", err)
	}
	if cfgFalse.ListenMentions {
		t.Fatal("expected explicit listen_mentions=false to be preserved")
	}

	var bad BoardConfig
	if err := json.Unmarshal([]byte(`{"id":123}`), &bad); err == nil {
		t.Fatal("expected JSON type mismatch error")
	}
}

func TestBoardConfigValidateAndClone(t *testing.T) {
	goodRule := TriggerRule{
		ID:      "r1",
		Name:    "Implement",
		Enabled: true,
		Event:   EventLaneEnter,
		LaneID:  "ready",
		AgentID: "coder",
		Prompt:  "Implement this ticket.",
	}

	valid := []BoardConfig{
		{ID: "local", Name: "Local", Source: SourceLocal, ListenMentions: true, LaneLabels: map[string]string{"ready": "status/ready"}, Rules: []TriggerRule{goodRule}},
		{ID: "docs_1", Name: "Docs", Source: SourceMarkdown, Path: "/tmp/docs"},
		{ID: "gitea-1", Name: "Gitea", Source: SourceGitea, BaseURL: "https://git.example.com", Repo: "org/app"},
		{ID: "gh.1", Name: "GitHub", Source: SourceGitHub, Repo: "org/app"},
		{ID: "gl-1", Name: "GitLab", Source: SourceGitLab, Repo: "group/sub/app"},
	}
	for _, cfg := range valid {
		if err := cfg.Validate(); err != nil {
			t.Fatalf("expected %+v to validate, got %v", cfg, err)
		}
	}

	// Verify Clone deep copies maps and slices.
	cloned := valid[0].Clone()
	cloned.LaneLabels["ready"] = "changed"
	cloned.Rules[0].Prompt = "changed"
	if valid[0].LaneLabels["ready"] != "status/ready" || valid[0].Rules[0].Prompt != "Implement this ticket." {
		t.Fatal("Clone did not isolate LaneLabels or Rules")
	}

	invalid := []struct {
		name string
		cfg  BoardConfig
		want error
	}{
		{"empty id", BoardConfig{Name: "A", Source: SourceLocal}, ErrInvalidConfig},
		{"dotdot id", BoardConfig{ID: "a..b", Name: "A", Source: SourceLocal}, ErrInvalidConfig},
		{"leading dash id", BoardConfig{ID: "-bad", Name: "A", Source: SourceLocal}, ErrInvalidConfig},
		{"slash id", BoardConfig{ID: "a/b", Name: "A", Source: SourceLocal}, ErrInvalidConfig},
		{"empty name", BoardConfig{ID: "a", Name: "   ", Source: SourceLocal}, ErrInvalidConfig},
		{"bad source", BoardConfig{ID: "a", Name: "A", Source: "unknown"}, ErrInvalidConfig},
		{"markdown missing path", BoardConfig{ID: "a", Name: "A", Source: SourceMarkdown}, ErrInvalidConfig},
		{"gitea missing base_url", BoardConfig{ID: "a", Name: "A", Source: SourceGitea, Repo: "o/r"}, ErrInvalidConfig},
		{"gitea bad repo", BoardConfig{ID: "a", Name: "A", Source: SourceGitea, BaseURL: "https://g", Repo: "noslash"}, ErrInvalidConfig},
		{"github bad repo empty part", BoardConfig{ID: "a", Name: "A", Source: SourceGitHub, Repo: "org/"}, ErrInvalidConfig},
		{"gitlab missing repo", BoardConfig{ID: "a", Name: "A", Source: SourceGitLab}, ErrInvalidConfig},
		{"invalid rule", BoardConfig{ID: "a", Name: "A", Source: SourceLocal, Rules: []TriggerRule{{ID: ""}}}, ErrInvalidRule},
		{"duplicate rule id", BoardConfig{ID: "a", Name: "A", Source: SourceLocal, Rules: []TriggerRule{goodRule, goodRule}}, ErrInvalidRule},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if !errors.Is(err, tc.want) {
				t.Fatalf("got err %v, want %v", err, tc.want)
			}
		})
	}
}

func TestTriggerRuleValidateAndMatches(t *testing.T) {
	badRules := []TriggerRule{
		{ID: "", Event: EventLaneEnter, AgentID: "a", Prompt: "p"},
		{ID: "1", Event: "bad", AgentID: "a", Prompt: "p"},
		{ID: "1", Event: EventLaneEnter, AgentID: " ", Prompt: "p"},
		{ID: "1", Event: EventLaneEnter, AgentID: "a", Prompt: ""},
	}
	for _, r := range badRules {
		if err := r.Validate(); !errors.Is(err, ErrInvalidRule) {
			t.Fatalf("expected ErrInvalidRule for %+v, got %v", r, err)
		}
	}

	ev := BoardEvent{
		Kind:      EventLaneEnter,
		BoardID:   "b1",
		ItemID:    "42",
		LaneID:    "ready",
		CommentID: "c1",
		ReviewID:  "pr7",
		Revision:  "rev1",
	}
	if key := ev.DedupKey(); key != "lane_enter|b1|42|ready|c1|pr7|rev1" {
		t.Fatalf("unexpected dedup key: %q", key)
	}

	r := TriggerRule{ID: "r1", Enabled: true, Event: EventLaneEnter, LaneID: "ready", AgentID: "a", Prompt: "go"}
	if !r.Matches(ev) {
		t.Fatal("expected matching rule")
	}
	r.LaneID = ""
	if !r.Matches(ev) {
		t.Fatal("expected wildcard lane rule to match")
	}
	r.LaneID = "done"
	if r.Matches(ev) {
		t.Fatal("expected non-matching lane to fail")
	}
	r.LaneID = "ready"
	r.Enabled = false
	if r.Matches(ev) {
		t.Fatal("expected disabled rule not to match")
	}
	r.Enabled = true
	r.Event = EventComment
	if r.Matches(ev) {
		t.Fatal("expected different event kind not to match")
	}
}

func TestItemCloneAndDefaultLanes(t *testing.T) {
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	it := Item{
		ID:       "1",
		Key:      "local#1",
		BoardID:  "local",
		Title:    "Test",
		Labels:   []string{"bug"},
		Created:  now,
		Updated:  now,
		Comments: []ItemComment{{ID: "c1", Body: "hi"}},
		Reviews:  []LinkedReview{{ID: "pr1", State: ReviewOpen, CheckState: CheckPending}},
	}
	cp := it.Clone()
	cp.Labels[0] = "feat"
	cp.Comments[0].Body = "bye"
	cp.Reviews[0].State = ReviewMerged
	if it.Labels[0] != "bug" || it.Comments[0].Body != "hi" || it.Reviews[0].State != ReviewOpen {
		t.Fatal("Item.Clone did not deep copy slices")
	}

	lanes := DefaultLocalLanes()
	if len(lanes) != 5 || !lanes[4].Terminal || lanes[4].ID != Done {
		t.Fatalf("unexpected default local lanes: %+v", lanes)
	}
}

func TestActorTokenOmittedInJSONAndReviewSubmissionValidate(t *testing.T) {
	a := Actor{AgentID: "coder", Handle: "@coder", AccountID: "acc1", UserID: "u1", Token: "secret-token"}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal actor: %v", err)
	}
	if strings.Contains(string(b), "secret-token") {
		t.Fatalf("actor token leaked into JSON: %s", b)
	}

	cursor := SyncCursor{ETag: "v1", Extra: map[string]string{"page": "2"}}
	cc := cursor.Clone()
	cc.Extra["page"] = "3"
	if cursor.Extra["page"] != "2" {
		t.Fatal("SyncCursor.Clone did not deep copy Extra")
	}

	validSubs := []ReviewSubmission{
		{Action: ReviewActionApprove},
		{Action: ReviewActionRequestChanges, Body: "fix tests"},
		{Action: ReviewActionComment, Body: "lgtm"},
		{Action: ReviewActionComment, Comments: []InlineComment{{Path: "a.go", Line: 10, Body: "nit"}}},
	}
	for _, s := range validSubs {
		if err := s.Validate(); err != nil {
			t.Fatalf("expected valid review submission %+v, got %v", s, err)
		}
	}

	invalidSubs := []ReviewSubmission{
		{Action: ReviewAction("nope")},
		{Action: ReviewActionComment},
		{Action: ReviewActionApprove, Comments: []InlineComment{{Path: "", Line: 1, Body: "x"}}},
		{Action: ReviewActionApprove, Comments: []InlineComment{{Path: "a.go", Line: 0, Body: "x"}}},
		{Action: ReviewActionApprove, Comments: []InlineComment{{Path: "a.go", Line: 1, Body: "  "}}},
	}
	for _, s := range invalidSubs {
		if err := s.Validate(); err == nil {
			t.Fatalf("expected invalid review submission error for %+v", s)
		}
	}
}
