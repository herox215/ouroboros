package gitlab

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
		ID:     "gl-1",
		Name:   "GitLab",
		Source: board.SourceGitLab,
		Repo:   "acme/sub/app",
	}
	b, err := reg.Build(cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if _, ok := b.(board.ReviewBackend); !ok {
		t.Fatal("expected ReviewBackend")
	}

	if _, err := New(board.BoardConfig{ID: "bad"}, nil, nil); err == nil {
		t.Fatal("expected validate error")
	}
	badURL := cfg
	badURL.BaseURL = "ftp://gitlab.example.com"
	if _, err := New(badURL, nil, nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("expected invalid base_url error, got %v", err)
	}
}

func TestUserAndPipelineHelpers(t *testing.T) {
	var nilUser *glUser
	if nilUser.name() != "" || nilUser.idString() != "" {
		t.Fatal("expected empty nil user")
	}
	u := &glUser{ID: 88, Username: "tanuki"}
	if u.name() != "tanuki" || u.idString() != "88" {
		t.Fatalf("unexpected user: %q %q", u.name(), u.idString())
	}
	if mapPipelineStatus(nil) != board.CheckUnknown ||
		mapPipelineStatus(&glPipeline{Status: "success"}) != board.CheckSuccess ||
		mapPipelineStatus(&glPipeline{Status: "failed"}) != board.CheckFailure ||
		mapPipelineStatus(&glPipeline{Status: "running"}) != board.CheckPending ||
		mapPipelineStatus(&glPipeline{Status: "manual"}) != board.CheckUnknown {
		t.Fatal("unexpected mapPipelineStatus")
	}
	if toLinkedReview(glMergeRequest{IID: 1, State: "merged"}).State != board.ReviewMerged ||
		toLinkedReview(glMergeRequest{IID: 2, State: "closed"}).State != board.ReviewClosed ||
		toLinkedReview(glMergeRequest{IID: 3, State: "opened"}).State != board.ReviewOpen {
		t.Fatal("unexpected MR states")
	}
}

func TestSyncLabelLanesETagAndRelatedMRs(t *testing.T) {
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	step := 0

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "gl-read" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ep := r.URL.EscapedPath()
		switch ep {
		case "/api/v4/projects/acme%2Fapp/issues":
			if r.Header.Get("If-None-Match") == `"e1"` && step == 1 {
				w.Header().Set("ETag", `"e1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]glIssue{})
				return
			}
			if step == 0 {
				w.Header().Set("ETag", `"e1"`)
				w.Header().Set("Link", fmt.Sprintf(`<%s/api/v4/projects/acme%%2Fapp/issues?page=2>; rel="next"`, srv.URL))
				_ = json.NewEncoder(w).Encode([]glIssue{
					{
						IID: 1, Title: "Fix", Description: "desc", State: "opened",
						WebURL: "https://gl/1", Author: &glUser{ID: 10, Username: "alice"},
						Labels: []string{"status/ready"}, CreatedAt: t1, UpdatedAt: t1,
					},
				})
				return
			}
			if r.URL.Query().Get("updated_after") == "" {
				t.Errorf("expected updated_after on incremental sync")
			}
			w.Header().Set("ETag", `"e2"`)
			_ = json.NewEncoder(w).Encode([]glIssue{
				{IID: 1, Title: "Fix", State: "closed", Author: &glUser{ID: 10, Username: "alice"}, CreatedAt: t1, UpdatedAt: t2},
			})
		case "/api/v4/projects/acme%2Fapp/issues/1/notes":
			notes := []glNote{
				{ID: 100, Body: "changed label", System: true, Author: &glUser{ID: 1, Username: "sys"}},
				{ID: 101, Body: "real note", System: false, Author: &glUser{ID: 42, Username: "bot"}, CreatedAt: t1, UpdatedAt: t1},
			}
			if step == 2 {
				notes = append(notes, glNote{ID: 102, Body: "second", Author: &glUser{ID: 12, Username: "bob"}, CreatedAt: t2, UpdatedAt: t2})
			}
			_ = json.NewEncoder(w).Encode(notes)
		case "/api/v4/projects/acme%2Fapp/issues/1/related_merge_requests":
			_ = json.NewEncoder(w).Encode([]glMergeRequest{
				{IID: 9, Title: "MR 9", State: "opened", SourceBranch: "fix/1", TargetBranch: "main", HeadPipeline: &glPipeline{Status: "success"}, UpdatedAt: t1},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := board.BoardConfig{
		ID: "gl-1", Name: "GL", Source: board.SourceGitLab,
		BaseURL: srv.URL, Repo: "acme/app", ReadAccount: "acc-gl",
		LaneLabels: map[string]string{"ready": "status/ready"},
	}
	a, err := New(cfg, func(string) (string, error) { return "gl-read", nil }, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res1, err := a.Sync(ctx, board.SyncCursor{})
	if err != nil || !res1.Changed || len(res1.Items) != 1 || res1.Items[0].LaneID != "ready" {
		t.Fatalf("unexpected res1: %+v %v", res1, err)
	}
	if len(res1.Items[0].Comments) != 1 || res1.Items[0].Comments[0].AuthorID != "42" {
		t.Fatalf("expected 1 non-system note with AuthorID=42, got %+v", res1.Items[0].Comments)
	}
	if len(res1.Items[0].Reviews) != 1 || res1.Items[0].Reviews[0].CheckState != board.CheckSuccess {
		t.Fatalf("unexpected linked MRs: %+v", res1.Items[0].Reviews)
	}

	step = 1
	res2, err := a.Sync(ctx, res1.Cursor)
	if err != nil || res2.Changed {
		t.Fatalf("expected 304, got %+v %v", res2, err)
	}

	step = 2
	res3, err := a.Sync(ctx, res1.Cursor)
	if err != nil || !res3.Changed || len(res3.Events) != 2 {
		t.Fatalf("expected 2 events, got %+v %v", res3, err)
	}
}

func TestSyncIssueBoardsAndErrors(t *testing.T) {
	failPath := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ep := r.URL.EscapedPath()
		if ep == failPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch ep {
		case "/api/v4/projects/acme%2Fapp/issues":
			_ = json.NewEncoder(w).Encode([]glIssue{{IID: 1, Title: "T", State: "opened", Labels: []string{"Doing"}}})
		case "/api/v4/projects/acme%2Fapp/issues/1/notes":
			_ = json.NewEncoder(w).Encode([]glNote{})
		case "/api/v4/projects/acme%2Fapp/issues/1/related_merge_requests":
			_ = json.NewEncoder(w).Encode([]glMergeRequest{})
		case "/api/v4/projects/acme%2Fapp/boards":
			_ = json.NewEncoder(w).Encode([]glBoard{
				{
					ID: 7, Name: "Dev Board",
					Lists: []glBoardList{
						{ID: 10, Label: nil},
						{ID: 11, Label: &struct {
							Name string `json:"name"`
						}{Name: "Doing"}},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	cfg := board.BoardConfig{
		ID: "gl-b", Name: "GL Board", Source: board.SourceGitLab,
		BaseURL: srv.URL, Repo: "acme/app", Project: "Dev Board",
	}
	a, _ := New(cfg, nil, srv.Client())
	res, err := a.Sync(ctx, board.SyncCursor{})
	if err != nil || len(res.Lanes) != 3 || res.Items[0].LaneID != "11" {
		t.Fatalf("unexpected board sync: %+v %v", res, err)
	}

	// Board not found
	cfgMissing := cfg
	cfgMissing.Project = "NoSuchBoard"
	aMissing, _ := New(cfgMissing, nil, srv.Client())
	if _, err := aMissing.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatal("expected board not found error")
	}

	// Read token error
	cfgTok := cfg
	cfgTok.ReadAccount = "bad"
	aTok, _ := New(cfgTok, func(string) (string, error) { return "", errors.New("boom") }, srv.Client())
	if _, err := aTok.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatal("expected read token error")
	}

	for _, fp := range []string{
		"/api/v4/projects/acme%2Fapp/issues",
		"/api/v4/projects/acme%2Fapp/boards",
		"/api/v4/projects/acme%2Fapp/issues/1/notes",
		"/api/v4/projects/acme%2Fapp/issues/1/related_merge_requests",
	} {
		failPath = fp
		if _, err := a.Sync(ctx, board.SyncCursor{}); err == nil {
			t.Fatalf("expected error on %s", fp)
		}
	}
}

func TestWriteOperationsAndReviewBackend(t *testing.T) {
	failPath := ""
	currentState := "opened"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "act-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ep := r.URL.EscapedPath()
		if ep == failPath || r.Method+" "+ep == failPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch {
		case r.Method == http.MethodPost && ep == "/api/v4/projects/acme%2Fapp/issues":
			_ = json.NewEncoder(w).Encode(glIssue{IID: 1, Title: "New", State: "opened", Labels: []string{"status/ready"}})
		case r.Method == http.MethodGet && ep == "/api/v4/projects/acme%2Fapp/issues/1":
			_ = json.NewEncoder(w).Encode(glIssue{IID: 1, Title: "Cur", State: currentState, Labels: []string{"bug", "status/ready"}})
		case r.Method == http.MethodPut && ep == "/api/v4/projects/acme%2Fapp/issues/1":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			st := currentState
			if body["state_event"] == "close" {
				st = "closed"
			} else if body["state_event"] == "reopen" {
				st = "opened"
			}
			_ = json.NewEncoder(w).Encode(glIssue{IID: 1, Title: "Edited", State: st, Labels: []string{"bug", "status/wip"}})
		case r.Method == http.MethodPost && ep == "/api/v4/projects/acme%2Fapp/issues/1/notes":
			_ = json.NewEncoder(w).Encode(glNote{ID: 61, Body: "hi", Author: &glUser{ID: 5, Username: "bot"}})
		case r.Method == http.MethodGet && ep == "/api/v4/projects/acme%2Fapp/merge_requests/9/changes":
			_ = json.NewEncoder(w).Encode(glMRChanges{
				IID:      9,
				DiffRefs: glDiffRefs{BaseSHA: "b1", StartSHA: "s1", HeadSHA: "h1"},
				Changes: []glChange{
					{OldPath: "a.go", NewPath: "a.go", Diff: "@@ -1 +1 @@"},
					{OldPath: "new.go", NewPath: "new.go", NewFile: true, Diff: "+x"},
					{OldPath: "del.go", NewPath: "del.go", DeletedFile: true, Diff: "-x"},
					{OldPath: "old.go", NewPath: "ren.go", RenamedFile: true},
				},
			})
		case r.Method == http.MethodGet && ep == "/api/v4/projects/acme%2Fapp/merge_requests/9/notes":
			_ = json.NewEncoder(w).Encode([]glNote{
				{ID: 1, Body: "sys", System: true},
				{ID: 2, Body: "new line", Author: &glUser{ID: 5, Username: "bot"}, Position: &glNotePosition{NewPath: "a.go", NewLine: 10}},
				{ID: 3, Body: "old line", Author: &glUser{ID: 5, Username: "bot"}, Position: &glNotePosition{NewPath: "a.go", OldLine: 4}},
			})
		case r.Method == http.MethodPost && ep == "/api/v4/projects/acme%2Fapp/merge_requests/9/approve":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && ep == "/api/v4/projects/acme%2Fapp/merge_requests/9/notes":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && ep == "/api/v4/projects/acme%2Fapp/merge_requests/9/discussions":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && ep == "/api/v4/projects/acme%2Fapp/merge_requests":
			_ = json.NewEncoder(w).Encode(glMergeRequest{IID: 22, Title: "Draft: New MR", State: "opened", SourceBranch: "feat", TargetBranch: "main"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	actor := board.Actor{Token: "act-tok"}
	noTok := board.Actor{}

	cfg := board.BoardConfig{
		ID: "gl-1", Name: "GL", Source: board.SourceGitLab,
		BaseURL: srv.URL, Repo: "acme/app",
		LaneLabels: map[string]string{"ready": "status/ready", "wip": "status/wip"},
	}
	a, _ := New(cfg, nil, srv.Client())

	// Create
	if _, err := a.Create(ctx, noTok, board.CreateInput{Title: "X"}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.Create(ctx, actor, board.CreateInput{}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatal("expected title error")
	}
	if it, err := a.Create(ctx, actor, board.CreateInput{Title: "New", LaneID: "ready"}); err != nil || it.ID != "1" {
		t.Fatalf("Create failed: %+v %v", it, err)
	}
	failPath = "POST /api/v4/projects/acme%2Fapp/issues"
	if _, err := a.Create(ctx, actor, board.CreateInput{Title: "New"}); err == nil {
		t.Fatal("expected create error")
	}
	failPath = ""

	// Edit
	if _, err := a.Edit(ctx, noTok, "1", board.EditPatch{}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.Edit(ctx, actor, "bad", board.EditPatch{}); err == nil {
		t.Fatal("expected bad id")
	}
	title, body := "Edited", "Body"
	lbls := []string{"bug"}
	if _, err := a.Edit(ctx, actor, "1", board.EditPatch{Title: &title, Body: &body, Labels: &lbls}); err != nil {
		t.Fatalf("Edit failed: %v", err)
	}
	failPath = "PUT /api/v4/projects/acme%2Fapp/issues/1"
	if _, err := a.Edit(ctx, actor, "1", board.EditPatch{Title: &title}); err == nil {
		t.Fatal("expected edit error")
	}
	failPath = ""

	// Move (close, then reopen)
	if _, err := a.Move(ctx, noTok, "1", "closed"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.Move(ctx, actor, "bad", "closed"); err == nil {
		t.Fatal("expected bad id")
	}
	if it, err := a.Move(ctx, actor, "1", "closed"); err != nil || it.LaneID != "closed" {
		t.Fatalf("Move close failed: %+v %v", it, err)
	}
	currentState = "closed"
	if it, err := a.Move(ctx, actor, "1", "wip"); err != nil || it.LaneID != "wip" {
		t.Fatalf("Move reopen failed: %+v %v", it, err)
	}
	currentState = "opened"
	failPath = "GET /api/v4/projects/acme%2Fapp/issues/1"
	if _, err := a.Move(ctx, actor, "1", "wip"); err == nil {
		t.Fatal("expected get error")
	}
	failPath = "PUT /api/v4/projects/acme%2Fapp/issues/1"
	if _, err := a.Move(ctx, actor, "1", "wip"); err == nil {
		t.Fatal("expected put error")
	}
	failPath = ""
	// Move resolveLanes error when Project is set and boards endpoint fails
	cfgBadBoard := cfg
	cfgBadBoard.Project = "Missing"
	aBadBoard, _ := New(cfgBadBoard, nil, srv.Client())
	if _, err := aBadBoard.Move(ctx, actor, "1", "wip"); err == nil {
		t.Fatal("expected resolveLanes error in Move")
	}

	// Comment
	if _, err := a.Comment(ctx, noTok, "1", "hi"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.Comment(ctx, actor, "bad", "hi"); err == nil {
		t.Fatal("expected bad id")
	}
	if c, err := a.Comment(ctx, actor, "1", "hi"); err != nil || c.AuthorID != "5" {
		t.Fatalf("Comment failed: %+v %v", c, err)
	}
	failPath = "POST /api/v4/projects/acme%2Fapp/issues/1/notes"
	if _, err := a.Comment(ctx, actor, "1", "hi"); err == nil {
		t.Fatal("expected comment error")
	}
	failPath = ""

	// GetReviewDiff
	if _, err := a.GetReviewDiff(ctx, noTok, "9"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.GetReviewDiff(ctx, actor, "bad"); err == nil {
		t.Fatal("expected bad id")
	}
	diff, err := a.GetReviewDiff(ctx, actor, "9")
	if err != nil || diff.HeadSHA != "h1" || len(diff.Files) != 4 || !strings.Contains(diff.Patch, "a.go") {
		t.Fatalf("GetReviewDiff failed: %+v %v", diff, err)
	}
	failPath = "/api/v4/projects/acme%2Fapp/merge_requests/9/changes"
	if _, err := a.GetReviewDiff(ctx, actor, "9"); err == nil {
		t.Fatal("expected changes error")
	}
	failPath = ""

	// ListReviewComments
	if _, err := a.ListReviewComments(ctx, noTok, "9"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.ListReviewComments(ctx, actor, "bad"); err == nil {
		t.Fatal("expected bad id")
	}
	rc, err := a.ListReviewComments(ctx, actor, "9")
	if err != nil || len(rc) != 2 || rc[0].Side != "RIGHT" || rc[1].Side != "LEFT" {
		t.Fatalf("ListReviewComments failed: %+v %v", rc, err)
	}
	failPath = "/api/v4/projects/acme%2Fapp/merge_requests/9/notes"
	if _, err := a.ListReviewComments(ctx, actor, "9"); err == nil {
		t.Fatal("expected notes error")
	}
	failPath = ""

	// SubmitReview
	if err := a.SubmitReview(ctx, noTok, "9", board.ReviewSubmission{Action: board.ReviewActionApprove}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if err := a.SubmitReview(ctx, actor, "9", board.ReviewSubmission{Action: "bad"}); err == nil {
		t.Fatal("expected validation error")
	}
	if err := a.SubmitReview(ctx, actor, "bad", board.ReviewSubmission{Action: board.ReviewActionApprove}); err == nil {
		t.Fatal("expected bad id")
	}
	sub := board.ReviewSubmission{
		Action:    board.ReviewActionApprove,
		Body:      "LGTM",
		CommitSHA: "h1",
		Comments: []board.InlineComment{
			{Path: "a.go", Line: 5, Side: "LEFT", Body: "old"},
			{Path: "a.go", Line: 10, Side: "RIGHT", Body: "new"},
		},
	}
	if err := a.SubmitReview(ctx, actor, "9", sub); err != nil {
		t.Fatalf("SubmitReview approve+comments failed: %v", err)
	}
	for _, fp := range []string{
		"POST /api/v4/projects/acme%2Fapp/merge_requests/9/approve",
		"POST /api/v4/projects/acme%2Fapp/merge_requests/9/notes",
		"GET /api/v4/projects/acme%2Fapp/merge_requests/9/changes",
		"POST /api/v4/projects/acme%2Fapp/merge_requests/9/discussions",
	} {
		failPath = fp
		if err := a.SubmitReview(ctx, actor, "9", sub); err == nil {
			t.Fatalf("expected SubmitReview error on %s", fp)
		}
	}
	failPath = ""

	// CreateReview
	if _, err := a.CreateReview(ctx, noTok, board.CreateReviewInput{Title: "P", HeadBranch: "f", BaseBranch: "m"}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.CreateReview(ctx, actor, board.CreateReviewInput{}); err == nil {
		t.Fatal("expected validation error")
	}
	if lr, err := a.CreateReview(ctx, actor, board.CreateReviewInput{Title: "New MR", HeadBranch: "feat", BaseBranch: "main", Draft: true}); err != nil || lr.Number != 22 {
		t.Fatalf("CreateReview failed: %+v %v", lr, err)
	}
	failPath = "POST /api/v4/projects/acme%2Fapp/merge_requests"
	if _, err := a.CreateReview(ctx, actor, board.CreateReviewInput{Title: "New MR", HeadBranch: "feat", BaseBranch: "main"}); err == nil {
		t.Fatal("expected create review error")
	}
}
