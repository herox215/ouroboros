package github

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
		ID:     "gh-1",
		Name:   "GitHub",
		Source: board.SourceGitHub,
		Repo:   "acme/app",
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
	badURL.BaseURL = "ftp://api.github.com"
	if _, err := New(badURL, nil, nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("expected invalid base_url error, got %v", err)
	}
	badRepo := cfg
	badRepo.Repo = "a/b/c"
	if _, err := New(badRepo, nil, nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("expected invalid repo error, got %v", err)
	}
}

func TestUserHelpersAndCheckStates(t *testing.T) {
	var nilUser *ghUser
	if nilUser.name() != "" || nilUser.idString() != "" {
		t.Fatal("expected empty nil user")
	}
	u := &ghUser{ID: 77, Login: "octocat"}
	if u.name() != "octocat" || u.idString() != "77" {
		t.Fatalf("unexpected user: %q %q", u.name(), u.idString())
	}
	if mapCheckState("success") != board.CheckSuccess ||
		mapCheckState("failure") != board.CheckFailure ||
		mapCheckState("error") != board.CheckFailure ||
		mapCheckState("pending") != board.CheckPending ||
		mapCheckState("other") != board.CheckUnknown {
		t.Fatal("unexpected mapCheckState")
	}
	now := time.Now()
	if toLinkedReview(ghPull{Number: 1, State: "closed"}, board.CheckUnknown).State != board.ReviewClosed {
		t.Fatal("expected closed state")
	}
	if toLinkedReview(ghPull{Number: 2, State: "closed", MergedAt: &now}, board.CheckSuccess).State != board.ReviewMerged {
		t.Fatal("expected merged state")
	}
}

func TestSyncLabelLanesETagAndLinkedPRs(t *testing.T) {
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	step := 0

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gh-read" ||
			r.Header.Get("Accept") != "application/vnd.github+json" ||
			r.Header.Get("User-Agent") != "ouroboros" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/repos/acme/app/issues":
			if r.Header.Get("If-None-Match") == `"e1"` && step == 1 {
				w.Header().Set("ETag", `"e1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]ghIssue{
					{Number: 99, Title: "PR item", State: "open", PullRequest: &struct{}{}},
				})
				return
			}
			if step == 0 {
				w.Header().Set("ETag", `"e1"`)
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/issues?page=2>; rel="next"`, srv.URL))
				_ = json.NewEncoder(w).Encode([]ghIssue{
					{
						Number: 1, Title: "Bug", Body: "desc", State: "open",
						User: &ghUser{ID: 10, Login: "alice"}, Labels: []ghLabel{{Name: "status/ready"}},
						CreatedAt: t1, UpdatedAt: t1,
					},
				})
				return
			}
			if r.URL.Query().Get("since") == "" {
				t.Errorf("expected since param on incremental sync")
			}
			w.Header().Set("ETag", `"e2"`)
			_ = json.NewEncoder(w).Encode([]ghIssue{
				{Number: 1, Title: "Bug", State: "closed", User: &ghUser{ID: 10, Login: "alice"}, CreatedAt: t1, UpdatedAt: t2},
			})
		case "/repos/acme/app/issues/1/comments":
			comments := []ghComment{{ID: 500, Body: "c1", User: &ghUser{ID: 11, Login: "bot"}, CreatedAt: t1, UpdatedAt: t1}}
			if step == 2 {
				comments = append(comments, ghComment{ID: 501, Body: "c2", User: &ghUser{ID: 12, Login: "bob"}, CreatedAt: t2, UpdatedAt: t2})
			}
			_ = json.NewEncoder(w).Encode(comments)
		case "/repos/acme/app/pulls":
			_ = json.NewEncoder(w).Encode([]ghPull{
				{Number: 10, Title: "Chore", State: "open", Head: ghPRBranch{Ref: "chore"}},
				{Number: 11, Title: "Fixes #1", State: "open", Head: ghPRBranch{Ref: "fix/1", SHA: "sha1"}, Base: ghPRBranch{Ref: "main"}, UpdatedAt: t1},
				{Number: 12, Title: "Refs #1", State: "open", Head: ghPRBranch{Ref: "fix/no-sha", SHA: ""}, Base: ghPRBranch{Ref: "main"}, UpdatedAt: t1},
				{Number: 13, Title: "Err #1", State: "open", Head: ghPRBranch{Ref: "fix/err", SHA: "badsha"}, Base: ghPRBranch{Ref: "main"}, UpdatedAt: t1},
			})
		case "/repos/acme/app/commits/sha1/status":
			_ = json.NewEncoder(w).Encode(ghStatus{State: "pending"})
		case "/repos/acme/app/commits/badsha/status":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := board.BoardConfig{
		ID: "gh-1", Name: "GH", Source: board.SourceGitHub,
		BaseURL: srv.URL, Repo: "acme/app", ReadAccount: "acc-gh",
		LaneLabels: map[string]string{"ready": "status/ready"},
	}
	a, err := New(cfg, func(string) (string, error) { return "gh-read", nil }, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res1, err := a.Sync(ctx, board.SyncCursor{})
	if err != nil || !res1.Changed || len(res1.Items) != 1 || res1.Items[0].LaneID != "ready" {
		t.Fatalf("unexpected res1: %+v %v", res1, err)
	}
	if len(res1.Items[0].Comments) != 1 || res1.Items[0].Comments[0].AuthorID != "11" {
		t.Fatalf("unexpected comments: %+v", res1.Items[0].Comments)
	}
	if len(res1.Items[0].Reviews) != 3 || res1.Items[0].Reviews[0].CheckState != board.CheckPending {
		t.Fatalf("unexpected reviews: %+v", res1.Items[0].Reviews)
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

func TestSyncProjectsV2AndErrors(t *testing.T) {
	failPath := ""
	gqlMode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == failPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode([]ghIssue{{Number: 1, Title: "T", State: "open"}})
		case "/repos/acme/app/issues/1/comments":
			_ = json.NewEncoder(w).Encode([]ghComment{})
		case "/repos/acme/app/pulls":
			_ = json.NewEncoder(w).Encode([]ghPull{})
		case "/graphql":
			switch gqlMode {
			case "err":
				_, _ = w.Write([]byte(`{"errors":[{"message":"bad query"}]}`))
			case "missing":
				_, _ = w.Write([]byte(`{"data":{"node":null}}`))
			default:
				_, _ = w.Write([]byte(`{"data":{"node":{"id":"PVT_1","field":{"id":"FLD_1","options":[{"id":"opt_todo","name":"Todo"},{"id":"opt_done","name":"Done"}]},"items":{"nodes":[{"id":"PVTI_0","content":null},{"id":"PVTI_1","content":{"number":1},"fieldValueByName":{"optionId":"opt_todo"}}]}}}}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	cfg := board.BoardConfig{
		ID: "gh-p2", Name: "GH P2", Source: board.SourceGitHub,
		BaseURL: srv.URL, Repo: "acme/app", Project: "PVT_1",
	}
	a, _ := New(cfg, nil, srv.Client())
	res, err := a.Sync(ctx, board.SyncCursor{})
	if err != nil || len(res.Lanes) != 2 || !res.Lanes[1].Terminal || res.Items[0].LaneID != "opt_todo" {
		t.Fatalf("unexpected project v2 sync: %+v %v", res, err)
	}

	gqlMode = "err"
	if _, err := a.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatal("expected graphql error")
	}
	gqlMode = "missing"
	if _, err := a.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatal("expected missing project error")
	}
	gqlMode = "ok"

	// Read token error
	cfgTok := cfg
	cfgTok.ReadAccount = "bad"
	aTok, _ := New(cfgTok, func(string) (string, error) { return "", errors.New("boom") }, srv.Client())
	if _, err := aTok.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatal("expected read token error")
	}

	for _, fp := range []string{"/repos/acme/app/issues", "/graphql", "/repos/acme/app/pulls", "/repos/acme/app/issues/1/comments"} {
		failPath = fp
		if _, err := a.Sync(ctx, board.SyncCursor{}); err == nil {
			t.Fatalf("expected sync error on %s", fp)
		}
	}
}

func TestWriteOperationsAndReviewBackend(t *testing.T) {
	failPath := ""
	mutErr := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer act-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == failPath || r.Method+" "+r.URL.Path == failPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/issues":
			_ = json.NewEncoder(w).Encode(ghIssue{Number: 1, Title: "New", State: "open", Labels: []ghLabel{{Name: "status/ready"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/1":
			_ = json.NewEncoder(w).Encode(ghIssue{Number: 1, Title: "Cur", State: "open", Labels: []ghLabel{{Name: "bug"}, {Name: "status/ready"}}})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/app/issues/1":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			state := "open"
			if s, ok := body["state"].(string); ok {
				state = s
			}
			_ = json.NewEncoder(w).Encode(ghIssue{Number: 1, Title: "Edited", State: state, Labels: []ghLabel{{Name: "bug"}, {Name: "status/wip"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			q, _ := body["query"].(string)
			if strings.Contains(q, "mutation") {
				if mutErr {
					_, _ = w.Write([]byte(`{"errors":[{"message":"mutation failed"}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"data":{}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"node":{"id":"PVT_1","field":{"id":"FLD_1","options":[{"id":"opt_todo","name":"Todo"},{"id":"opt_done","name":"Done"}]},"items":{"nodes":[{"id":"PVTI_1","content":{"number":1},"fieldValueByName":{"optionId":"opt_todo"}}]}}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/issues/1/comments":
			_ = json.NewEncoder(w).Encode(ghComment{ID: 60, Body: "hi", User: &ghUser{ID: 5, Login: "bot"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/9":
			_ = json.NewEncoder(w).Encode(ghPull{Number: 9, Title: "PR 9", Head: ghPRBranch{Ref: "feat", SHA: "h1"}, Base: ghPRBranch{Ref: "main", SHA: "b1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/9/files":
			_ = json.NewEncoder(w).Encode([]ghFileDiff{{Filename: "a.go", Status: "modified", Patch: "@@ -1 +1 @@"}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls/9/comments":
			_ = json.NewEncoder(w).Encode([]ghReviewComment{{ID: 71, Body: "nit", Path: "a.go", OriginalLine: 8, Side: "RIGHT", User: &ghUser{ID: 5, Login: "bot"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls/9/reviews":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls":
			_ = json.NewEncoder(w).Encode(ghPull{Number: 20, Title: "New PR", State: "open", Head: ghPRBranch{Ref: "feat"}, Base: ghPRBranch{Ref: "main"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	actor := board.Actor{Token: "act-tok"}
	noTok := board.Actor{}

	cfg := board.BoardConfig{
		ID: "gh-1", Name: "GH", Source: board.SourceGitHub,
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
	it, err := a.Create(ctx, actor, board.CreateInput{Title: "New", LaneID: "ready"})
	if err != nil || it.ID != "1" {
		t.Fatalf("Create failed: %+v %v", it, err)
	}
	failPath = "POST /repos/acme/app/issues"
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
	failPath = "PATCH /repos/acme/app/issues/1"
	if _, err := a.Edit(ctx, actor, "1", board.EditPatch{Title: &title}); err == nil {
		t.Fatal("expected edit error")
	}
	failPath = ""

	// Move (label mode)
	if _, err := a.Move(ctx, noTok, "1", "wip"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.Move(ctx, actor, "bad", "wip"); err == nil {
		t.Fatal("expected bad id")
	}
	if it, err := a.Move(ctx, actor, "1", "closed"); err != nil || it.LaneID != "closed" {
		t.Fatalf("Move closed failed: %+v %v", it, err)
	}
	failPath = "GET /repos/acme/app/issues/1"
	if _, err := a.Move(ctx, actor, "1", "wip"); err == nil {
		t.Fatal("expected get error")
	}
	failPath = "PATCH /repos/acme/app/issues/1"
	if _, err := a.Move(ctx, actor, "1", "wip"); err == nil {
		t.Fatal("expected patch error")
	}
	failPath = ""

	// Move (Projects v2 mode)
	cfgP2 := cfg
	cfgP2.Project = "PVT_1"
	aP2, _ := New(cfgP2, nil, srv.Client())
	if it, err := aP2.Move(ctx, actor, "1", "opt_done"); err != nil || it.LaneID != "opt_done" {
		t.Fatalf("Move project v2 failed: %+v %v", it, err)
	}
	if _, err := aP2.Move(ctx, actor, "999", "opt_done"); !errors.Is(err, board.ErrItemNotFound) {
		t.Fatalf("expected ErrItemNotFound for issue not in project, got %v", err)
	}
	mutErr = true
	if _, err := aP2.Move(ctx, actor, "1", "opt_done"); err == nil {
		t.Fatal("expected graphql mutation error")
	}
	mutErr = false
	failPath = "/graphql"
	if _, err := aP2.Move(ctx, actor, "1", "opt_done"); err == nil {
		t.Fatal("expected graphql http error")
	}
	failPath = "PATCH /repos/acme/app/issues/1"
	if _, err := aP2.Move(ctx, actor, "1", "opt_done"); err == nil {
		t.Fatal("expected patch error in project move")
	}
	failPath = ""

	// Trigger HTTP error specifically on mutation (2nd graphql call)
	gqlCalls := 0
	srvMutFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gqlCalls++
		if gqlCalls == 1 {
			_, _ = w.Write([]byte(`{"data":{"node":{"id":"PVT_1","field":{"id":"FLD_1","options":[{"id":"opt_done","name":"Done"}]},"items":{"nodes":[{"id":"PVTI_1","content":{"number":1}}]}}}}`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srvMutFail.Close()
	cfgMutFail := cfgP2
	cfgMutFail.BaseURL = srvMutFail.URL
	aMutFail, _ := New(cfgMutFail, nil, srvMutFail.Client())
	if _, err := aMutFail.Move(ctx, actor, "1", "opt_done"); err == nil {
		t.Fatal("expected mutation HTTP error")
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
	failPath = "POST /repos/acme/app/issues/1/comments"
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
	if err != nil || diff.HeadSHA != "h1" || !strings.Contains(diff.Patch, "a.go") {
		t.Fatalf("GetReviewDiff failed: %+v %v", diff, err)
	}
	for _, fp := range []string{"/repos/acme/app/pulls/9", "/repos/acme/app/pulls/9/files"} {
		failPath = fp
		if _, err := a.GetReviewDiff(ctx, actor, "9"); err == nil {
			t.Fatalf("expected error for %s", fp)
		}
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
	if err != nil || len(rc) != 1 || rc[0].Line != 8 {
		t.Fatalf("ListReviewComments failed: %+v %v", rc, err)
	}
	failPath = "/repos/acme/app/pulls/9/comments"
	if _, err := a.ListReviewComments(ctx, actor, "9"); err == nil {
		t.Fatal("expected list comments error")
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
	if err := a.SubmitReview(ctx, actor, "9", board.ReviewSubmission{
		Action:    board.ReviewActionRequestChanges,
		Body:      "fix",
		CommitSHA: "h1",
		Comments:  []board.InlineComment{{Path: "a.go", Line: 5, Body: "nit"}},
	}); err != nil {
		t.Fatalf("SubmitReview failed: %v", err)
	}
	if err := a.SubmitReview(ctx, actor, "9", board.ReviewSubmission{Action: board.ReviewActionApprove}); err != nil {
		t.Fatalf("SubmitReview approve failed: %v", err)
	}

	// CreateReview
	if _, err := a.CreateReview(ctx, noTok, board.CreateReviewInput{Title: "P", HeadBranch: "f", BaseBranch: "m"}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("expected fail-closed auth")
	}
	if _, err := a.CreateReview(ctx, actor, board.CreateReviewInput{}); err == nil {
		t.Fatal("expected validation error")
	}
	if lr, err := a.CreateReview(ctx, actor, board.CreateReviewInput{Title: "New PR", HeadBranch: "feat", BaseBranch: "main", Draft: true}); err != nil || lr.Number != 20 {
		t.Fatalf("CreateReview failed: %+v %v", lr, err)
	}
	failPath = "POST /repos/acme/app/pulls"
	if _, err := a.CreateReview(ctx, actor, board.CreateReviewInput{Title: "New PR", HeadBranch: "feat", BaseBranch: "main"}); err == nil {
		t.Fatal("expected create review error")
	}
}
