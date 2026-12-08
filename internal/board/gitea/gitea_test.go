package gitea

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/board"
)

func TestNewAndRegister(t *testing.T) {
	reg := board.NewRegistry()
	if err := Register(reg, nil, nil); err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	cfg := board.BoardConfig{
		ID:      "gt-1",
		Name:    "Gitea",
		Source:  board.SourceGitea,
		BaseURL: "https://git.example.com/",
		Repo:    "acme/app",
	}
	b, err := reg.Build(cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if _, ok := b.(board.ReviewBackend); !ok {
		t.Fatal("expected ReviewBackend")
	}

	// Invalid config
	if _, err := New(board.BoardConfig{ID: "bad"}, nil, nil); err == nil {
		t.Fatal("expected validate error")
	}
	// Invalid base URL
	badURL := cfg
	badURL.BaseURL = "ftp://git.example.com"
	if _, err := New(badURL, nil, nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("expected invalid base_url error, got %v", err)
	}
	// Multi-segment repo fails SplitRepo
	badRepo := cfg
	badRepo.Repo = "a/b/c"
	if _, err := New(badRepo, nil, nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("expected invalid repo error, got %v", err)
	}
}

func TestUserHelpersAndCheckStates(t *testing.T) {
	var nilUser *gtUser
	if nilUser.name() != "" || nilUser.idString() != "" {
		t.Fatal("expected empty nil user")
	}
	u := &gtUser{ID: 42, Username: "alice"}
	if u.name() != "alice" || u.idString() != "42" {
		t.Fatalf("unexpected user: %q %q", u.name(), u.idString())
	}
	if mapCheckState("success") != board.CheckSuccess ||
		mapCheckState("failure") != board.CheckFailure ||
		mapCheckState("error") != board.CheckFailure ||
		mapCheckState("pending") != board.CheckPending ||
		mapCheckState("other") != board.CheckUnknown {
		t.Fatal("unexpected mapCheckState result")
	}
	prClosed := toLinkedReview(gtPull{Number: 5, State: "closed"}, board.CheckUnknown)
	if prClosed.State != board.ReviewClosed {
		t.Fatalf("expected closed review state, got %q", prClosed.State)
	}
	prMerged := toLinkedReview(gtPull{Number: 6, State: "closed", Merged: true}, board.CheckSuccess)
	if prMerged.State != board.ReviewMerged {
		t.Fatalf("expected merged review state, got %q", prMerged.State)
	}
}

func TestSyncLabelLanesETagAndLinkedPRs(t *testing.T) {
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	syncStep := 0

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token read-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/api/v1/repos/acme/app/issues":
			if r.Header.Get("If-None-Match") == `"etag-1"` && syncStep == 1 {
				w.Header().Set("ETag", `"etag-1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]gtIssue{
					{ID: 20, Number: 2, Title: "PR shadow", State: "open", PullRequest: &struct{}{}},
				})
				return
			}
			if syncStep == 0 {
				w.Header().Set("ETag", `"etag-1"`)
				w.Header().Set("Link", fmt.Sprintf(`<%s/api/v1/repos/acme/app/issues?page=2>; rel="next"`, srv.URL))
				_ = json.NewEncoder(w).Encode([]gtIssue{
					{
						ID: 10, Number: 1, Title: "Fix bug", Body: "details", State: "open",
						HTMLURL: "https://git/1", User: &gtUser{ID: 7, Login: "alice"},
						Labels:    []gtLabel{{ID: 1, Name: "status/ready"}},
						CreatedAt: t1, UpdatedAt: t1,
					},
				})
				return
			}
			// syncStep == 2: incremental since update
			if r.URL.Query().Get("since") == "" {
				t.Errorf("expected since query param on incremental sync")
			}
			w.Header().Set("ETag", `"etag-2"`)
			_ = json.NewEncoder(w).Encode([]gtIssue{
				{
					ID: 10, Number: 1, Title: "Fix bug", State: "closed",
					User: &gtUser{ID: 7, Login: "alice"}, CreatedAt: t1, UpdatedAt: t2,
				},
			})
		case r.URL.Path == "/api/v1/repos/acme/app/issues/1/comments":
			comments := []gtComment{
				{ID: 101, Body: "first", User: &gtUser{ID: 99, Login: "bot"}, CreatedAt: t1, UpdatedAt: t1},
			}
			if syncStep == 2 {
				comments = append(comments, gtComment{ID: 102, Body: "second", User: &gtUser{ID: 8, Login: "bob"}, CreatedAt: t2, UpdatedAt: t2})
			}
			_ = json.NewEncoder(w).Encode(comments)
		case r.URL.Path == "/api/v1/repos/acme/app/pulls":
			_ = json.NewEncoder(w).Encode([]gtPull{
				{Number: 11, Title: "Unrelated PR", State: "open", Head: gtPRBranch{Ref: "chore", SHA: ""}},
				{Number: 12, Title: "Closes #1", State: "open", Head: gtPRBranch{Ref: "fix/1", SHA: "abc123"}, Base: gtPRBranch{Ref: "main"}, UpdatedAt: t1},
				{Number: 13, Title: "Also #1", State: "open", Head: gtPRBranch{Ref: "fix/other", SHA: ""}, Base: gtPRBranch{Ref: "main"}, UpdatedAt: t1},
				{Number: 14, Title: "Failing status #1", State: "open", Head: gtPRBranch{Ref: "fix/err", SHA: "badsha"}, Base: gtPRBranch{Ref: "main"}, UpdatedAt: t1},
			})
		case r.URL.Path == "/api/v1/repos/acme/app/commits/abc123/status":
			_ = json.NewEncoder(w).Encode(gtStatus{State: "success"})
		case r.URL.Path == "/api/v1/repos/acme/app/commits/badsha/status":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := board.BoardConfig{
		ID: "gt-1", Name: "Gitea", Source: board.SourceGitea,
		BaseURL: srv.URL, Repo: "acme/app", ReadAccount: "acc-read",
		LaneLabels: map[string]string{"ready": "status/ready"},
	}
	adapter, err := New(cfg, func(id string) (string, error) { return "read-tok", nil }, srv.Client())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()
	res1, err := adapter.Sync(ctx, board.SyncCursor{})
	if err != nil || !res1.Changed || len(res1.Items) != 1 || res1.Items[0].LaneID != "ready" {
		t.Fatalf("unexpected res1: %+v %v", res1, err)
	}
	if len(res1.Items[0].Comments) != 1 || res1.Items[0].Comments[0].AuthorID != "99" {
		t.Fatalf("expected comment with AuthorID=99, got %+v", res1.Items[0].Comments)
	}
	if len(res1.Items[0].Reviews) != 3 || res1.Items[0].Reviews[0].CheckState != board.CheckSuccess || res1.Items[0].Reviews[1].CheckState != board.CheckUnknown || res1.Items[0].Reviews[2].CheckState != board.CheckUnknown {
		t.Fatalf("unexpected linked reviews: %+v", res1.Items[0].Reviews)
	}

	// Step 1: 304 Not Modified
	syncStep = 1
	res2, err := adapter.Sync(ctx, res1.Cursor)
	if err != nil || res2.Changed {
		t.Fatalf("expected 304 Changed=false, got %+v %v", res2, err)
	}

	// Step 2: incremental update
	syncStep = 2
	res3, err := adapter.Sync(ctx, res1.Cursor)
	if err != nil || !res3.Changed || len(res3.Events) != 2 {
		t.Fatalf("expected 2 events (lane_enter + comment), got %+v %v", res3, err)
	}
}

func TestSyncNativeProjectsAndErrors(t *testing.T) {
	failPath := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == failPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/api/v1/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]gtIssue{{ID: 1, Number: 1, Title: "T", State: "open"}})
		case "/api/v1/repos/acme/app/issues/1/comments":
			_ = json.NewEncoder(w).Encode([]gtComment{})
		case "/api/v1/repos/acme/app/pulls":
			_ = json.NewEncoder(w).Encode([]gtPull{})
		case "/api/v1/repos/acme/app/projects":
			_ = json.NewEncoder(w).Encode([]gtProject{{ID: 55, Title: "Sprint 1"}})
		case "/api/v1/projects/55/columns":
			_ = json.NewEncoder(w).Encode([]gtProjectColumn{{ID: 100, Title: "Todo"}, {ID: 200, Title: "Done"}})
		case "/api/v1/projects/columns/100/items":
			_ = json.NewEncoder(w).Encode([]gtIssue{{ID: 1, Number: 1}})
		case "/api/v1/projects/columns/200/items":
			_ = json.NewEncoder(w).Encode([]gtIssue{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	cfg := board.BoardConfig{
		ID: "gt-proj", Name: "Gitea Proj", Source: board.SourceGitea,
		BaseURL: srv.URL, Repo: "acme/app", Project: "Sprint 1",
	}
	adapter, err := New(cfg, nil, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	res, err := adapter.Sync(ctx, board.SyncCursor{})
	if err != nil || len(res.Lanes) != 2 || !res.Lanes[1].Terminal || res.Items[0].LaneID != "100" {
		t.Fatalf("unexpected project sync: %+v %v", res, err)
	}

	// Project by numeric ID
	cfgNum := cfg
	cfgNum.Project = "55"
	adapterNum, _ := New(cfgNum, nil, srv.Client())
	if _, err := adapterNum.Sync(ctx, board.SyncCursor{}); err != nil {
		t.Fatalf("numeric project sync failed: %v", err)
	}

	// Project not found
	cfgMissing := cfg
	cfgMissing.Project = "Nonexistent"
	adapterMissing, _ := New(cfgMissing, nil, srv.Client())
	if _, err := adapterMissing.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatal("expected project not found error")
	}

	// Read token error
	cfgTok := cfg
	cfgTok.ReadAccount = "bad-acc"
	adapterTok, _ := New(cfgTok, func(string) (string, error) { return "", errors.New("no token") }, srv.Client())
	if _, err := adapterTok.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatal("expected read token error")
	}

	// Error paths during Sync
	for _, p := range []string{
		"/api/v1/repos/acme/app/issues",
		"/api/v1/repos/acme/app/projects",
		"/api/v1/projects/55/columns",
		"/api/v1/projects/columns/100/items",
		"/api/v1/repos/acme/app/pulls",
		"/api/v1/repos/acme/app/issues/1/comments",
	} {
		failPath = p
		if _, err := adapter.Sync(ctx, board.SyncCursor{}); err == nil {
			t.Fatalf("expected Sync error when %s fails", p)
		}
	}
}

func TestWriteOperationsAndReviewBackend(t *testing.T) {
	failPath := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token act-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == failPath || r.Method+" "+r.URL.Path == failPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/app/labels":
			_ = json.NewEncoder(w).Encode([]gtLabel{{ID: 1, Name: "bug"}, {ID: 2, Name: "status/ready"}, {ID: 3, Name: "status/wip"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode(gtIssue{ID: 10, Number: 1, Title: "New Issue", State: "open", Labels: []gtLabel{{ID: 2, Name: "status/ready"}}})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/acme/app/issues/1":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			state := "open"
			if s, ok := body["state"].(string); ok {
				state = s
			}
			title := "Updated"
			if ti, ok := body["title"].(string); ok {
				title = ti
			}
			_ = json.NewEncoder(w).Encode(gtIssue{ID: 10, Number: 1, Title: title, State: state})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/app/issues/1":
			_ = json.NewEncoder(w).Encode(gtIssue{ID: 10, Number: 1, Title: "Current", State: "open", Labels: []gtLabel{{ID: 1, Name: "bug"}, {ID: 2, Name: "status/ready"}}})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/repos/acme/app/issues/1/labels":
			_ = json.NewEncoder(w).Encode([]gtLabel{{ID: 1, Name: "bug"}, {ID: 3, Name: "status/wip"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/columns/200/items":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/acme/app/issues/1/comments":
			_ = json.NewEncoder(w).Encode(gtComment{ID: 50, Body: "hello", User: &gtUser{ID: 7, Login: "bot"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/app/pulls/9":
			_ = json.NewEncoder(w).Encode(gtPull{Number: 9, Title: "PR 9", Head: gtPRBranch{Ref: "feat", SHA: "head1"}, Base: gtPRBranch{Ref: "main", SHA: "base1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/app/pulls/9.diff":
			_, _ = w.Write([]byte("diff --git a/a.go b/a.go\n"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/app/pulls/9/files":
			_ = json.NewEncoder(w).Encode([]gtFileDiff{{Filename: "a.go", Status: "modified", Patch: "@@ -1 +1 @@"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/app/pulls/9/reviews":
			_ = json.NewEncoder(w).Encode([]gtReview{{ID: 77, Body: "LGTM", User: &gtUser{ID: 3, Login: "rev"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/app/pulls/9/reviews/77/comments":
			_ = json.NewEncoder(w).Encode([]gtReviewComment{
				{ID: 88, Body: "nit", Path: "a.go", OriginalLine: 12, User: &gtUser{ID: 3, Login: "rev"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/acme/app/pulls/9/reviews":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/acme/app/pulls":
			_ = json.NewEncoder(w).Encode(gtPull{Number: 15, Title: "New PR", State: "open", Head: gtPRBranch{Ref: "feat"}, Base: gtPRBranch{Ref: "main"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	actor := board.Actor{Token: "act-tok"}
	noTok := board.Actor{}

	cfg := board.BoardConfig{
		ID: "gt-1", Name: "Gitea", Source: board.SourceGitea,
		BaseURL: srv.URL, Repo: "acme/app",
		LaneLabels: map[string]string{"ready": "status/ready", "wip": "status/wip"},
	}
	a, _ := New(cfg, nil, srv.Client())

	// Create
	if _, err := a.Create(ctx, noTok, board.CreateInput{Title: "X"}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on Create")
	}
	if _, err := a.Create(ctx, actor, board.CreateInput{}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatal("expected empty title error")
	}
	it, err := a.Create(ctx, actor, board.CreateInput{Title: "New Issue", Body: "desc", LaneID: "ready", Labels: []string{"bug"}})
	if err != nil || it.ID != "1" {
		t.Fatalf("Create failed: %+v %v", it, err)
	}
	failPath = "/api/v1/repos/acme/app/labels"
	if _, err := a.Create(ctx, actor, board.CreateInput{Title: "X", Labels: []string{"bug"}}); err == nil {
		t.Fatal("expected label resolve error")
	}
	failPath = "POST /api/v1/repos/acme/app/issues"
	if _, err := a.Create(ctx, actor, board.CreateInput{Title: "X"}); err == nil {
		t.Fatal("expected create post error")
	}
	failPath = ""

	// Edit
	if _, err := a.Edit(ctx, noTok, "1", board.EditPatch{}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on Edit")
	}
	if _, err := a.Edit(ctx, actor, "bad", board.EditPatch{}); err == nil {
		t.Fatal("expected invalid id error")
	}
	title, body := "Updated", "New body"
	lbls := []string{"bug"}
	it, err = a.Edit(ctx, actor, "1", board.EditPatch{Title: &title, Body: &body, Labels: &lbls})
	if err != nil || it.Title != "Updated" {
		t.Fatalf("Edit failed: %+v %v", it, err)
	}
	// Edit labels-only path (fetches issue after PUT labels)
	emptyLbls := []string{}
	if _, err := a.Edit(ctx, actor, "1", board.EditPatch{Labels: &emptyLbls}); err != nil {
		t.Fatalf("Edit labels-only failed: %v", err)
	}
	for _, fp := range []string{
		"PATCH /api/v1/repos/acme/app/issues/1",
		"/api/v1/repos/acme/app/labels",
		"PUT /api/v1/repos/acme/app/issues/1/labels",
		"GET /api/v1/repos/acme/app/issues/1",
	} {
		failPath = fp
		if fp == "PATCH /api/v1/repos/acme/app/issues/1" {
			if _, err := a.Edit(ctx, actor, "1", board.EditPatch{Title: &title}); err == nil {
				t.Fatalf("expected Edit error for %s", fp)
			}
		} else {
			if _, err := a.Edit(ctx, actor, "1", board.EditPatch{Labels: &lbls}); err == nil {
				t.Fatalf("expected Edit error for %s", fp)
			}
		}
	}
	failPath = ""

	// Move (label mode -> wip, then closed)
	if _, err := a.Move(ctx, noTok, "1", "wip"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on Move")
	}
	if _, err := a.Move(ctx, actor, "bad", "wip"); err == nil {
		t.Fatal("expected invalid id error")
	}
	it, err = a.Move(ctx, actor, "1", "wip")
	if err != nil || it.LaneID != "wip" {
		t.Fatalf("Move wip failed: %+v %v", it, err)
	}
	it, err = a.Move(ctx, actor, "1", "closed")
	if err != nil || it.LaneID != "closed" {
		t.Fatalf("Move closed failed: %+v %v", it, err)
	}
	for _, fp := range []string{
		"GET /api/v1/repos/acme/app/issues/1",
		"/api/v1/repos/acme/app/labels",
		"PUT /api/v1/repos/acme/app/issues/1/labels",
		"PATCH /api/v1/repos/acme/app/issues/1",
	} {
		failPath = fp
		if _, err := a.Move(ctx, actor, "1", "closed"); err == nil {
			t.Fatalf("expected Move error for %s", fp)
		}
	}
	failPath = ""

	// Move (project mode)
	cfgProj := cfg
	cfgProj.Project = "55"
	aProj, _ := New(cfgProj, nil, srv.Client())
	if _, err := aProj.Move(ctx, actor, "1", "bad-col"); err == nil {
		t.Fatal("expected invalid column id error")
	}
	it, err = aProj.Move(ctx, actor, "1", "200")
	if err != nil || it.LaneID != "200" {
		t.Fatalf("Move project column failed: %+v %v", it, err)
	}
	failPath = "POST /api/v1/projects/columns/200/items"
	if _, err := aProj.Move(ctx, actor, "1", "200"); err == nil {
		t.Fatal("expected project move error")
	}
	failPath = ""

	// Comment
	if _, err := a.Comment(ctx, noTok, "1", "hi"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on Comment")
	}
	if _, err := a.Comment(ctx, actor, "bad", "hi"); err == nil {
		t.Fatal("expected invalid id error")
	}
	c, err := a.Comment(ctx, actor, "1", "hello")
	if err != nil || c.ID != "50" || c.AuthorID != "7" {
		t.Fatalf("Comment failed: %+v %v", c, err)
	}
	failPath = "POST /api/v1/repos/acme/app/issues/1/comments"
	if _, err := a.Comment(ctx, actor, "1", "hello"); err == nil {
		t.Fatal("expected comment error")
	}
	failPath = ""

	// GetReviewDiff
	if _, err := a.GetReviewDiff(ctx, noTok, "9"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on GetReviewDiff")
	}
	if _, err := a.GetReviewDiff(ctx, actor, "bad"); err == nil {
		t.Fatal("expected invalid id error")
	}
	diff, err := a.GetReviewDiff(ctx, actor, "9")
	if err != nil || diff.HeadSHA != "head1" || !strings.Contains(diff.Patch, "a.go") || len(diff.Files) != 1 {
		t.Fatalf("GetReviewDiff failed: %+v %v", diff, err)
	}
	for _, fp := range []string{
		"/api/v1/repos/acme/app/pulls/9",
		"/api/v1/repos/acme/app/pulls/9.diff",
		"/api/v1/repos/acme/app/pulls/9/files",
	} {
		failPath = fp
		if _, err := a.GetReviewDiff(ctx, actor, "9"); err == nil {
			t.Fatalf("expected GetReviewDiff error for %s", fp)
		}
	}
	failPath = ""

	// ListReviewComments
	if _, err := a.ListReviewComments(ctx, noTok, "9"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on ListReviewComments")
	}
	if _, err := a.ListReviewComments(ctx, actor, "bad"); err == nil {
		t.Fatal("expected invalid id error")
	}
	rc, err := a.ListReviewComments(ctx, actor, "9")
	if err != nil || len(rc) != 2 || rc[1].Line != 12 {
		t.Fatalf("ListReviewComments failed: %+v %v", rc, err)
	}
	for _, fp := range []string{
		"/api/v1/repos/acme/app/pulls/9/reviews",
		"/api/v1/repos/acme/app/pulls/9/reviews/77/comments",
	} {
		failPath = fp
		if _, err := a.ListReviewComments(ctx, actor, "9"); err == nil {
			t.Fatalf("expected ListReviewComments error for %s", fp)
		}
	}
	failPath = ""

	// SubmitReview
	if err := a.SubmitReview(ctx, noTok, "9", board.ReviewSubmission{Action: board.ReviewActionApprove}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on SubmitReview")
	}
	if err := a.SubmitReview(ctx, actor, "9", board.ReviewSubmission{Action: "bad"}); err == nil {
		t.Fatal("expected validation error")
	}
	if err := a.SubmitReview(ctx, actor, "bad", board.ReviewSubmission{Action: board.ReviewActionApprove}); err == nil {
		t.Fatal("expected invalid id error")
	}
	if err := a.SubmitReview(ctx, actor, "9", board.ReviewSubmission{
		Action:    board.ReviewActionRequestChanges,
		Body:      "please fix",
		CommitSHA: "head1",
		Comments: []board.InlineComment{
			{Path: "a.go", Line: 5, Side: "LEFT", Body: "old line"},
			{Path: "a.go", Line: 10, Side: "RIGHT", Body: "new line"},
		},
	}); err != nil {
		t.Fatalf("SubmitReview request_changes failed: %v", err)
	}
	if err := a.SubmitReview(ctx, actor, "9", board.ReviewSubmission{Action: board.ReviewActionApprove}); err != nil {
		t.Fatalf("SubmitReview approve failed: %v", err)
	}

	// CreateReview
	if _, err := a.CreateReview(ctx, noTok, board.CreateReviewInput{Title: "P", HeadBranch: "f", BaseBranch: "m"}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth on CreateReview")
	}
	if _, err := a.CreateReview(ctx, actor, board.CreateReviewInput{}); err == nil {
		t.Fatal("expected validation error")
	}
	lr, err := a.CreateReview(ctx, actor, board.CreateReviewInput{Title: "New PR", Body: "desc", HeadBranch: "feat", BaseBranch: "main"})
	if err != nil || lr.Number != 15 {
		t.Fatalf("CreateReview failed: %+v %v", lr, err)
	}
	failPath = "POST /api/v1/repos/acme/app/pulls"
	if _, err := a.CreateReview(ctx, actor, board.CreateReviewInput{Title: "New PR", HeadBranch: "feat", BaseBranch: "main"}); err == nil {
		t.Fatal("expected CreateReview POST error")
	}
}
