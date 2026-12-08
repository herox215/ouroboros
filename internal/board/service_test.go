package board

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/agents"
	"ouroboros/internal/credentials"
	"ouroboros/internal/worktree"
)

type fakeBackend struct {
	lanes    []Lane
	items    []Item
	events   []BoardEvent
	imported *LegacyData

	syncErr    error
	createErr  error
	editErr    error
	moveErr    error
	commentErr error
	importErr  error

	diff         ReviewDiff
	reviewCmts   []ReviewComment
	submitErr    error
	createRevOut LinkedReview
	lastActor    Actor
}

func (f *fakeBackend) ImportLegacy(data *LegacyData) error {
	if f.importErr != nil {
		return f.importErr
	}
	f.imported = data
	f.lanes = slices.Clone(data.Lanes)
	f.items = slices.Clone(data.Items)
	return nil
}

func (f *fakeBackend) Sync(_ context.Context, cursor SyncCursor) (SyncResult, error) {
	if f.syncErr != nil {
		return SyncResult{}, f.syncErr
	}
	next := cursor.Clone()
	next.ETag = "v1"
	return SyncResult{
		Lanes:   slices.Clone(f.lanes),
		Items:   slices.Clone(f.items),
		Events:  slices.Clone(f.events),
		Cursor:  next,
		Changed: true,
	}, nil
}

func (f *fakeBackend) Create(_ context.Context, actor Actor, in CreateInput) (Item, error) {
	f.lastActor = actor
	if f.createErr != nil {
		return Item{}, f.createErr
	}
	it := Item{
		ID:     "10",
		Key:    "b#10",
		Title:  in.Title,
		Body:   in.Body,
		LaneID: in.LaneID,
		Labels: slices.Clone(in.Labels),
		Author: actor.Handle,
	}
	f.items = append(f.items, it)
	return it, nil
}

func (f *fakeBackend) Edit(_ context.Context, actor Actor, itemID string, patch EditPatch) (Item, error) {
	f.lastActor = actor
	if f.editErr != nil {
		return Item{}, f.editErr
	}
	for i := range f.items {
		if f.items[i].ID == itemID {
			if patch.Title != nil {
				f.items[i].Title = *patch.Title
			}
			if patch.Body != nil {
				f.items[i].Body = *patch.Body
			}
			return f.items[i], nil
		}
	}
	return Item{}, ErrItemNotFound
}

func (f *fakeBackend) Move(_ context.Context, actor Actor, itemID, laneID string) (Item, error) {
	f.lastActor = actor
	if f.moveErr != nil {
		return Item{}, f.moveErr
	}
	for i := range f.items {
		if f.items[i].ID == itemID {
			f.items[i].LaneID = laneID
			return f.items[i], nil
		}
	}
	return Item{}, ErrItemNotFound
}

func (f *fakeBackend) Comment(_ context.Context, actor Actor, itemID, body string) (ItemComment, error) {
	f.lastActor = actor
	if f.commentErr != nil {
		return ItemComment{}, f.commentErr
	}
	cmt := ItemComment{ID: "c1", Author: actor.Handle, AuthorID: actor.UserID, Body: body}
	return cmt, nil
}

type fakeReviewBackend struct {
	*fakeBackend
}

func (f *fakeReviewBackend) GetReviewDiff(_ context.Context, actor Actor, reviewID string) (ReviewDiff, error) {
	f.lastActor = actor
	d := f.diff
	d.ReviewID = reviewID
	return d, nil
}

func (f *fakeReviewBackend) ListReviewComments(_ context.Context, actor Actor, _ string) ([]ReviewComment, error) {
	f.lastActor = actor
	return f.reviewCmts, nil
}

func (f *fakeReviewBackend) SubmitReview(_ context.Context, actor Actor, _ string, _ ReviewSubmission) error {
	f.lastActor = actor
	return f.submitErr
}

func (f *fakeReviewBackend) CreateReview(_ context.Context, actor Actor, in CreateReviewInput) (LinkedReview, error) {
	f.lastActor = actor
	out := f.createRevOut
	if out.ID == "" {
		out = LinkedReview{ID: "pr-1", Title: in.Title, HeadBranch: in.HeadBranch, BaseBranch: in.BaseBranch, State: ReviewOpen}
	}
	return out, nil
}

func fakeForgeServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":42,"login":"gitea-bot","full_name":"Gitea Bot"}`))
		case "/user":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":99,"login":"gh-bot","name":"GitHub Bot"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestExtractMentionsAndMatching(t *testing.T) {
	got := ExtractMentions("Hey @Alice, cc @bob.dev and @ALICE! Ignore foo@bar.com, +a@b.de, @, and @..; ping (@carol-1).")
	want := []string{"alice", "bob.dev", "carol-1"}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractMentions = %v, want %v", got, want)
	}

	if !IsSelfEvent(BoardEvent{AuthorID: "42"}, Actor{UserID: "42"}) {
		t.Fatal("expected UserID match to be self event")
	}
	if !IsSelfEvent(BoardEvent{Author: "@Alice"}, Actor{Handle: "alice"}) {
		t.Fatal("expected handle match to be self event")
	}
	if IsSelfEvent(BoardEvent{Author: "bob", AuthorID: "2"}, Actor{Handle: "@alice", UserID: "1"}) {
		t.Fatal("expected different actor not to be self event")
	}

	agentList := []agents.Agent{
		{ID: agents.Archivist, Name: "Archivist"},
		{ID: agents.Thread, Name: ""},
		{ID: "dev-1", Name: "Dev Bot", Accounts: []string{"acc-other", "acc-1"}},
	}
	accList := []accounts.Account{
		{ID: "acc-1", Platform: accounts.PlatformGitea, BaseURL: "https://git.example.com", Username: "gitea-dev"},
		{ID: "acc-other", Platform: accounts.PlatformGitHub, BaseURL: "https://api.github.com", Username: "gh-dev"},
	}

	// No mentions.
	if m := MatchMentionedAgents("plain text", agentList, accList, BoardConfig{Source: SourceLocal}, "Alice"); len(m) != 0 {
		t.Fatalf("expected no matches, got %v", m)
	}
	// Local matching by profile name + display name + ID (deduped).
	localMatches := MatchMentionedAgents("ping @alice @dev-bot @dev-1 @unknown", agentList, accList, BoardConfig{Source: SourceLocal}, "Alice")
	if len(localMatches) != 2 || localMatches[0].AgentID != agents.Thread || localMatches[1].AgentID != "dev-1" {
		t.Fatalf("unexpected local matches: %+v", localMatches)
	}
	// Default thread fallback when profileName is empty.
	threadFallback := MatchMentionedAgents("ping @thread", []agents.Agent{{ID: agents.Thread}}, nil, BoardConfig{Source: SourceLocal}, "")
	if len(threadFallback) != 1 || threadFallback[0].AgentID != agents.Thread {
		t.Fatalf("expected thread fallback match, got %+v", threadFallback)
	}
	// Remote matching via assigned accounts.
	remoteCfg := BoardConfig{Source: SourceGitea, BaseURL: "https://git.example.com/"}
	remoteMatches := MatchMentionedAgents("review @gitea-dev and @gh-dev", agentList, accList, remoteCfg, "Alice")
	if len(remoteMatches) != 1 || remoteMatches[0].AgentID != "dev-1" || remoteMatches[0].Handle != "@gitea-dev" {
		t.Fatalf("unexpected remote matches: %+v", remoteMatches)
	}
	// Invalid remote BaseURL returns nil.
	if m := MatchMentionedAgents("@gitea-dev", agentList, accList, BoardConfig{Source: SourceGitea, BaseURL: "ftp://bad"}, "Alice"); len(m) != 0 {
		t.Fatalf("expected nil on invalid remote url, got %v", m)
	}
}

func TestServiceLegacyMigrationAndBasics(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

	// Validation errors in NewService.
	if _, err := NewService(ServiceOptions{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for empty DataDir, got %v", err)
	}
	if _, err := NewService(ServiceOptions{DataDir: dir}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil Registry, got %v", err)
	}

	// Create legacy board.json.
	legacyPath := filepath.Join(dir, "board.json")
	if err := os.WriteFile(legacyPath, []byte(`{"next":1,"tickets":[{"id":1,"title":"Legacy Ticket","text":"migrate me","column":"new"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	fb := &fakeBackend{}
	reg := NewRegistry()
	_ = reg.Register(SourceLocal, func(BoardConfig) (Backend, error) { return fb, nil })

	svc, err := NewService(ServiceOptions{
		DataDir:         dir,
		LegacyBoardPath: legacyPath,
		Registry:        reg,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if fb.imported == nil || len(fb.imported.Items) != 1 {
		t.Fatalf("expected legacy ticket imported, got %+v", fb.imported)
	}
	view, err := svc.GetBoard("local")
	if err != nil || len(view.Items) != 1 || view.Items[0].Title != "Legacy Ticket" {
		t.Fatalf("GetBoard(local) = %+v, %v", view, err)
	}
	if svc.ProfileName() != "" || svc.Worktrees() != nil {
		t.Fatalf("unexpected defaults: profile=%q wt=%v", svc.ProfileName(), svc.Worktrees())
	}

	// Migration error paths: invalid legacy JSON, missing local source, import failure.
	badDir := t.TempDir()
	badLegacy := filepath.Join(badDir, "board.json")
	_ = os.WriteFile(badLegacy, []byte("{bad"), 0o600)
	if _, err := NewService(ServiceOptions{DataDir: badDir, LegacyBoardPath: badLegacy, Registry: reg}); err == nil {
		t.Fatal("expected error for corrupt legacy board.json")
	}

	noLocalDir := t.TempDir()
	if _, err := NewService(ServiceOptions{DataDir: noLocalDir, LegacyBoardPath: legacyPath, Registry: NewRegistry()}); err == nil {
		t.Fatal("expected error when local backend not registered")
	}

	impFailDir := t.TempDir()
	impFailReg := NewRegistry()
	_ = impFailReg.Register(SourceLocal, func(BoardConfig) (Backend, error) {
		return &fakeBackend{importErr: errors.New("boom")}, nil
	})
	if _, err := NewService(ServiceOptions{DataDir: impFailDir, LegacyBoardPath: legacyPath, Registry: impFailReg}); err == nil {
		t.Fatal("expected error on ImportLegacy failure")
	}
}

func TestServiceFullLifecycleAndHTTPClient(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	forge := fakeForgeServer(t)

	creds := credentials.Open(dir)
	accStore := accounts.NewStoreWithClient(creds, forge.Client())
	agStore := agents.Open(filepath.Join(dir, "agents.json"))
	wtMgr := worktree.New(filepath.Join(dir, "worktrees"))

	localFB := &fakeBackend{
		lanes: DefaultLocalLanes(),
		items: []Item{{ID: "1", Key: "local#1", BoardID: "local", Title: "Init", LaneID: New}},
	}
	remoteFB := &fakeReviewBackend{
		fakeBackend: &fakeBackend{
			lanes: DefaultLocalLanes(),
			items: []Item{{ID: "7", Key: "forge#7", BoardID: "forge", Title: "PR Item", LaneID: Progress}},
			diff:  ReviewDiff{HeadSHA: "abc", Patch: "diff --git"},
			reviewCmts: []ReviewComment{
				{ID: "rc1", ReviewID: "pr-7", Author: "alice", Body: "LGTM"},
			},
		},
	}

	reg := NewRegistry()
	_ = reg.Register(SourceLocal, func(BoardConfig) (Backend, error) { return localFB, nil })
	_ = reg.Register(SourceGitea, func(BoardConfig) (Backend, error) { return remoteFB, nil })

	svc, err := NewService(ServiceOptions{
		DataDir:     dir,
		Registry:    reg,
		Accounts:    accStore,
		Agents:      agStore,
		Worktrees:   wtMgr,
		ProfileName: func() string { return "Ouro" },
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Serve over Unix socket and test via Client!
	sockDir, err := os.MkdirTemp("/tmp", "ouro-board-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ouro.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: svc.Handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	ctx := context.Background()
	client := NewHTTPClientWithProfile(sockPath, "prof-1")

	// Accounts API via HTTP client.
	acc, err := client.AddAccount(ctx, accounts.AddInput{
		Name:     "Gitea Bot",
		Platform: accounts.PlatformGitea,
		BaseURL:  forge.URL,
		Token:    "tok-gitea",
	})
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	acc, err = client.RenameAccount(ctx, acc.ID, "Gitea Primary")
	if err != nil || acc.Name != "Gitea Primary" {
		t.Fatalf("RenameAccount: %+v, %v", acc, err)
	}
	accs, err := client.ListAccounts(ctx)
	if err != nil || len(accs) != 1 {
		t.Fatalf("ListAccounts: %+v, %v", accs, err)
	}

	// Create a custom agent and assign acc to it; leave thread without account to test fail-closed!
	devAgent, err := agStore.Create(agents.Agent{Name: "Dev", Description: "codes"})
	if err != nil {
		t.Fatal(err)
	}
	if err := agStore.Update(devAgent.ID, agents.Change{Accounts: &[]string{acc.ID}}); err != nil {
		t.Fatal(err)
	}

	// Save local and remote boards.
	localCfg, err := client.SaveBoard(ctx, BoardConfig{
		ID:             "local",
		Name:           "Local",
		Source:         SourceLocal,
		ListenMentions: true,
	})
	if err != nil || localCfg.ID != "local" {
		t.Fatalf("SaveBoard(local): %+v, %v", localCfg, err)
	}
	if _, err := client.SaveBoard(ctx, BoardConfig{
		ID:             "forge",
		Name:           "Forge",
		Source:         SourceGitea,
		BaseURL:        forge.URL,
		Repo:           "acme/app",
		ReadAccount:    acc.ID,
		ListenMentions: true,
	}); err != nil {
		t.Fatalf("SaveBoard(forge): %v", err)
	}
	boards, err := client.ListBoards(ctx)
	if err != nil || len(boards) != 2 {
		t.Fatalf("ListBoards: %+v, %v", boards, err)
	}

	// Sync both boards.
	if _, err := client.SyncBoard(ctx, "local"); err != nil {
		t.Fatalf("SyncBoard(local): %v", err)
	}
	if _, err := client.SyncBoard(ctx, "forge"); err != nil {
		t.Fatalf("SyncBoard(forge): %v", err)
	}
	view, err := client.GetBoard(ctx, "local")
	if err != nil || len(view.Items) != 1 {
		t.Fatalf("GetBoard(local): %+v, %v", view, err)
	}

	// Local item CRUD via HTTP client.
	created, err := client.CreateItem(ctx, "local", agents.Thread, CreateInput{Title: "New Task", Body: "desc", LaneID: New})
	if err != nil || created.ID != "10" || created.Author != "@ouro" {
		t.Fatalf("CreateItem: %+v, %v", created, err)
	}
	gotItem, err := client.GetItem(ctx, "local", "10")
	if err != nil || gotItem.Title != "New Task" {
		t.Fatalf("GetItem: %+v, %v", gotItem, err)
	}
	newTitle := "Updated Task"
	edited, err := client.EditItem(ctx, "local", agents.Thread, "10", EditPatch{Title: &newTitle})
	if err != nil || edited.Title != newTitle {
		t.Fatalf("EditItem: %+v, %v", edited, err)
	}
	moved, err := client.MoveItem(ctx, "local", agents.Thread, "10", Ready)
	if err != nil || moved.LaneID != Ready {
		t.Fatalf("MoveItem: %+v, %v", moved, err)
	}
	cmt, err := client.CommentItem(ctx, "local", agents.Thread, "10", "hello")
	if err != nil || cmt.Body != "hello" {
		t.Fatalf("CommentItem: %+v, %v", cmt, err)
	}
	// Review on local board returns ErrReviewUnsupported.
	if _, err := client.GetReviewDiff(ctx, "local", agents.Thread, "1"); !errors.Is(err, ErrReviewUnsupported) {
		t.Fatalf("expected ErrReviewUnsupported on local board, got %v", err)
	}

	// Static permission guard on remote board: thread has no account -> ErrUnauthorized!
	if _, err := client.CreateItem(ctx, "forge", agents.Thread, CreateInput{Title: "Forbidden"}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for thread on forge, got %v", err)
	}
	// devAgent has acc -> allowed!
	if _, err := client.CreateItem(ctx, "forge", devAgent.ID, CreateInput{Title: "Allowed"}); err != nil {
		t.Fatalf("expected devAgent CreateItem to succeed, got %v", err)
	}
	if remoteFB.lastActor.Token != "tok-gitea" || remoteFB.lastActor.Handle != "@gitea-bot" {
		t.Fatalf("unexpected remote actor: %+v", remoteFB.lastActor)
	}

	// Reviews API on remote board via HTTP client.
	diff, err := client.GetReviewDiff(ctx, "forge", devAgent.ID, "pr-7")
	if err != nil || diff.ReviewID != "pr-7" || diff.HeadSHA != "abc" {
		t.Fatalf("GetReviewDiff: %+v, %v", diff, err)
	}
	rcmts, err := client.ListReviewComments(ctx, "forge", devAgent.ID, "pr-7")
	if err != nil || len(rcmts) != 1 {
		t.Fatalf("ListReviewComments: %+v, %v", rcmts, err)
	}
	if err := client.SubmitReview(ctx, "forge", devAgent.ID, "pr-7", ReviewSubmission{Action: ReviewActionApprove, Body: "ok"}); err != nil {
		t.Fatalf("SubmitReview: %v", err)
	}
	rev, err := client.CreateReview(ctx, "forge", devAgent.ID, CreateReviewInput{ItemID: "7", Title: "Fix", HeadBranch: "fix", BaseBranch: "main"})
	if err != nil || rev.ID != "pr-1" {
		t.Fatalf("CreateReview: %+v, %v", rev, err)
	}

	// Trigger Rules API via HTTP client.
	rule := TriggerRule{ID: "r1", Name: "Auto", Enabled: true, Event: EventLaneEnter, LaneID: Ready, AgentID: devAgent.ID, Prompt: "work"}
	savedRule, err := client.SaveRule(ctx, "forge", rule)
	if err != nil || savedRule.ID != "r1" {
		t.Fatalf("SaveRule: %+v, %v", savedRule, err)
	}
	// Replace existing rule.
	rule.Prompt = "work hard"
	if _, err := client.SaveRule(ctx, "forge", rule); err != nil {
		t.Fatalf("SaveRule update: %v", err)
	}
	// Unauthorized agent in rule is rejected.
	badRule := rule
	badRule.ID = "r2"
	badRule.AgentID = agents.Thread
	if _, err := client.SaveRule(ctx, "forge", badRule); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for unauthorized rule agent, got %v", err)
	}
	rules, err := client.ListRules(ctx, "forge")
	if err != nil || len(rules) != 1 || rules[0].Prompt != "work hard" {
		t.Fatalf("ListRules: %+v, %v", rules, err)
	}
	toggled, err := client.ToggleRule(ctx, "forge", "r1", false)
	if err != nil || toggled.Enabled {
		t.Fatalf("ToggleRule: %+v, %v", toggled, err)
	}
	if err := client.DeleteRule(ctx, "forge", "r1"); err != nil {
		t.Fatalf("DeleteRule: %v", err)
	}

	// Worktrees API via HTTP client.
	repoDir := initTestGitRepo(t, filepath.Join(dir, "repo"))
	lease, err := wtMgr.Acquire(ctx, worktree.AcquireRequest{BoardID: "local", RepoDir: repoDir, TicketKey: "10"})
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := svc.Runtime("local")
	_ = rt.PutWorktree(WorktreeState{ItemID: "10", Path: lease.Path, Branch: lease.Branch, RepoDir: repoDir, Created: now, Updated: now})

	wts, err := client.ListWorktrees(ctx, "local")
	if err != nil || len(wts) != 1 {
		t.Fatalf("ListWorktrees: %+v, %v", wts, err)
	}
	// Make dirty so non-force cleanup protects it.
	_ = os.WriteFile(filepath.Join(lease.Path, "dirty.txt"), []byte("x"), 0o644)
	cleanRes, err := client.CleanupWorktree(ctx, "local", "10", false)
	if err != nil || !cleanRes.Protected || cleanRes.Removed {
		t.Fatalf("expected protected worktree cleanup, got %+v, %v", cleanRes, err)
	}
	if wtState, ok := rt.Worktree("10"); !ok || !wtState.Protected {
		t.Fatalf("expected runtime worktree marked protected, got %+v (%v)", wtState, ok)
	}
	// Force cleanup removes it.
	cleanRes, err = client.CleanupWorktree(ctx, "local", "10", true)
	if err != nil || !cleanRes.Removed {
		t.Fatalf("expected force cleanup removal, got %+v, %v", cleanRes, err)
	}
	if _, ok := rt.Worktree("10"); ok {
		t.Fatal("expected worktree deleted from runtime store")
	}

	// RemoveAccount also strips it from devAgent!
	if err := client.RemoveAccount(ctx, acc.ID); err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}
	agList, _ := agStore.List("Ouro")
	for _, a := range agList {
		if a.ID == devAgent.ID && len(a.Accounts) != 0 {
			t.Fatalf("expected account removed from agent, still has %v", a.Accounts)
		}
	}

	// DeleteBoard via HTTP client.
	if err := client.DeleteBoard(ctx, "forge"); err != nil {
		t.Fatalf("DeleteBoard: %v", err)
	}
	if _, err := client.GetBoard(ctx, "forge"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound after delete, got %v", err)
	}
}

func TestServiceErrorBranchesAndEdgeCases(t *testing.T) {
	dir := t.TempDir()
	forge := fakeForgeServer(t)
	creds := credentials.Open(dir)
	accStore := accounts.NewStoreWithClient(creds, forge.Client())

	ghAcc, err := accStore.Add(context.Background(), accounts.AddInput{
		Name:     "GH",
		Platform: accounts.PlatformGitHub,
		BaseURL:  forge.URL,
		Token:    "tok-gh",
	})
	if err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	fb := &fakeBackend{lanes: DefaultLocalLanes()}
	_ = reg.Register(SourceLocal, func(BoardConfig) (Backend, error) { return fb, nil })
	_ = reg.Register(SourceGitea, func(BoardConfig) (Backend, error) { return fb, nil })

	// Service without accounts/agents/worktrees stores.
	bare, err := NewService(ServiceOptions{DataDir: dir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bare.ListAccounts(); err == nil {
		t.Fatal("expected error without accounts store")
	}
	if _, err := bare.AddAccount(context.Background(), accounts.AddInput{}); err == nil {
		t.Fatal("expected error without accounts store")
	}
	if _, err := bare.RenameAccount("a", "b"); err == nil {
		t.Fatal("expected error without accounts store")
	}
	if err := bare.RemoveAccount("a"); err == nil {
		t.Fatal("expected error without accounts store")
	}
	if _, err := bare.ListWorktrees(""); err == nil {
		t.Fatal("expected error without worktree manager")
	}
	if _, err := bare.CleanupWorktree(context.Background(), "local", "1", false); err == nil {
		t.Fatal("expected error without worktree manager")
	}

	// SaveBoard validation errors.
	if _, err := bare.SaveBoard(BoardConfig{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}
	if _, err := bare.SaveBoard(BoardConfig{ID: "md", Name: "MD", Source: SourceMarkdown, Path: "/tmp/md"}); !errors.Is(err, ErrUnknownSource) {
		t.Fatalf("expected ErrUnknownSource, got %v", err)
	}
	if _, err := bare.SaveBoard(BoardConfig{ID: "gt", Name: "GT", Source: SourceGitea, BaseURL: forge.URL, Repo: "a/b"}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized without accounts store, got %v", err)
	}
	if _, err := bare.SaveBoard(BoardConfig{
		ID: "l1", Name: "L1", Source: SourceLocal,
		Rules: []TriggerRule{{ID: "r1", Enabled: true, Event: EventComment, AgentID: agents.Archivist, Prompt: "p"}},
	}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for reserved agent rule, got %v", err)
	}

	// Service with accounts store (no agents store) for remote read_account validation.
	withAcc, err := NewService(ServiceOptions{DataDir: t.TempDir(), Registry: reg, Accounts: accStore})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := withAcc.SaveBoard(BoardConfig{ID: "gt", Name: "GT", Source: SourceGitea, BaseURL: forge.URL, Repo: "a/b"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for missing read_account, got %v", err)
	}
	if _, err := withAcc.SaveBoard(BoardConfig{ID: "gt", Name: "GT", Source: SourceGitea, BaseURL: forge.URL, Repo: "a/b", ReadAccount: "missing"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for missing account ID, got %v", err)
	}
	if _, err := withAcc.SaveBoard(BoardConfig{ID: "gt", Name: "GT", Source: SourceGitea, BaseURL: "ftp://bad", Repo: "a/b", ReadAccount: ghAcc.ID}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for bad BaseURL, got %v", err)
	}
	if _, err := withAcc.SaveBoard(BoardConfig{ID: "gt", Name: "GT", Source: SourceGitea, BaseURL: forge.URL, Repo: "a/b", ReadAccount: ghAcc.ID}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for mismatched platform account, got %v", err)
	}
	// RemoveAccount without agents store succeeds.
	if err := withAcc.RemoveAccount(ghAcc.ID); err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}
	if err := withAcc.RemoveAccount("nonexistent"); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Unknown board / item / rule errors.
	_, _ = bare.SaveBoard(BoardConfig{ID: "local", Name: "Local", Source: SourceLocal})
	if _, err := bare.GetItem("missing", "1"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := bare.GetItem("local", "999"); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("expected ErrItemNotFound, got %v", err)
	}
	if _, _, _, err := bare.AuthorizeActor("local", "unknown-agent"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for unknown agent, got %v", err)
	}
	if err := bare.SubmitReview(context.Background(), "local", agents.Thread, "1", ReviewSubmission{Action: "bad"}); err == nil {
		t.Fatal("expected validation error for bad review submission")
	}
	if _, err := bare.ListRules("missing"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := bare.SaveRule("local", TriggerRule{}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule, got %v", err)
	}
	if _, err := bare.SaveRule("missing", TriggerRule{ID: "r1", Event: EventComment, AgentID: agents.Thread, Prompt: "hi"}); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := bare.ToggleRule("missing", "r1", true); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := bare.ToggleRule("local", "missing", true); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule, got %v", err)
	}
	if err := bare.DeleteRule("missing", "r1"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if err := bare.DeleteRule("local", "missing"); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule, got %v", err)
	}
	if err := bare.DeleteBoard("missing"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}

	// Backend errors propagate.
	fb.syncErr = errors.New("sync fail")
	if _, err := bare.SyncBoard(context.Background(), "local"); err == nil {
		t.Fatal("expected sync error")
	}
	fb.syncErr = nil
	fb.createErr = errors.New("create fail")
	if _, err := bare.CreateItem(context.Background(), "local", agents.Thread, CreateInput{Title: "x"}); err == nil {
		t.Fatal("expected create error")
	}
	fb.createErr = nil
	fb.editErr = errors.New("edit fail")
	if _, err := bare.EditItem(context.Background(), "local", agents.Thread, "1", EditPatch{}); err == nil {
		t.Fatal("expected edit error")
	}
	fb.editErr = nil
	fb.moveErr = errors.New("move fail")
	if _, err := bare.MoveItem(context.Background(), "local", agents.Thread, "1", Ready); err == nil {
		t.Fatal("expected move error")
	}
	fb.moveErr = nil
	fb.commentErr = errors.New("comment fail")
	if _, err := bare.CommentItem(context.Background(), "local", agents.Thread, "1", "hi"); err == nil {
		t.Fatal("expected comment error")
	}
	fb.commentErr = nil
	// Comment on item not yet in runtime cache still succeeds.
	if _, err := bare.CommentItem(context.Background(), "local", agents.Thread, "non-cached", "hi"); err != nil {
		t.Fatalf("CommentItem on non-cached item: %v", err)
	}

	// HTTP PUT /boards/{boardID} and bad JSON handling + generic error + non-JSON error.
	ts := httptest.NewServer(bare.Handler())
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/boards/putboard", strings.NewReader(`{"name":"Put Board","source":"local"}`))
	resp, err := ts.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /boards/putboard: %v, status=%v", err, resp)
	}
	_ = resp.Body.Close()

	resp, err = ts.Client().Post(ts.URL+"/boards", "application/json", strings.NewReader("{bad"))
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad JSON, got %v, %v", err, resp)
	}
	_ = resp.Body.Close()

	// HTTP client error decoding for non-JSON response & plain error & marshal/dial error.
	badClient := NewHTTPClient("/nonexistent/ouro-does-not-exist.sock")
	if _, err := badClient.ListBoards(context.Background()); err == nil {
		t.Fatal("expected dial error")
	}
	plainErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boards":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("plain text"))
		default:
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(apiError{Error: "generic conflict"})
		}
	}))
	defer plainErrSrv.Close()
	c := &Client{http: plainErrSrv.Client()}
	if err := c.do(context.Background(), http.MethodGet, "/boards", nil, nil); err == nil {
		t.Fatal("expected error for non-unix host")
	}
	// Inject roundTripper pointing to plainErrSrv.
	c.http = &http.Client{Transport: rewriteHostTransport{base: plainErrSrv.URL, rt: plainErrSrv.Client().Transport}}
	if err := c.do(context.Background(), http.MethodGet, "/boards", nil, nil); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected 500 error, got %v", err)
	}
	if err := c.do(context.Background(), http.MethodGet, "/other", nil, nil); err == nil || err.Error() != "generic conflict" {
		t.Fatalf("expected generic conflict, got %v", err)
	}
	if err := c.do(context.Background(), http.MethodPost, "/boards", make(chan int), nil); err == nil {
		t.Fatal("expected marshal error")
	}
	if err := c.do(context.Background(), "BAD\nMETHOD", "/boards", nil, nil); err == nil {
		t.Fatal("expected NewRequest error")
	}
}

type rewriteHostTransport struct {
	base string
	rt   http.RoundTripper
}

func (r rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(r.base, "http://")
	return r.rt.RoundTrip(clone)
}

func initTestGitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	return dir
}

func TestServiceFailurePaths(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)

	// 1. Corrupt agents.json triggers lookupAgent error.
	dir := t.TempDir()
	agPath := filepath.Join(dir, "agents.json")
	_ = os.WriteFile(agPath, []byte("{corrupt"), 0o600)
	reg := NewRegistry()
	_ = reg.Register(SourceLocal, func(BoardConfig) (Backend, error) { return &fakeBackend{}, nil })
	_ = reg.Register(SourceGitea, func(BoardConfig) (Backend, error) { return nil, errors.New("factory boom") })

	svc, err := NewService(ServiceOptions{
		DataDir:   dir,
		Registry:  reg,
		Agents:    agents.Open(agPath),
		Worktrees: worktree.New(filepath.Join(dir, "wt")),
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	// Manually write configs to test missing/corrupt runtime & factory failures.
	_ = svc.configs.Save([]BoardConfig{
		{ID: "local", Name: "Local", Source: SourceLocal, Rules: []TriggerRule{{ID: "r1", Event: EventComment, AgentID: agents.Thread, Prompt: "p"}}},
		{ID: "gt", Name: "GT", Source: SourceGitea, BaseURL: "https://git.example.com", Repo: "a/b"},
	})
	if _, _, _, err := svc.AuthorizeActor("local", agents.Thread); err == nil {
		t.Fatal("expected agents.Store read error")
	}
	if _, _, _, err := svc.AuthorizeActor("missing", agents.Thread); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, _, _, err := svc.AuthorizeActor("gt", agents.Thread); err == nil {
		t.Fatal("expected factory error")
	}
	// Auth errors through item/review wrappers.
	if _, err := svc.EditItem(ctx, "missing", agents.Thread, "1", EditPatch{}); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := svc.MoveItem(ctx, "missing", agents.Thread, "1", Ready); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := svc.CommentItem(ctx, "missing", agents.Thread, "1", "hi"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := svc.ListReviewComments(ctx, "missing", agents.Thread, "1"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if err := svc.SubmitReview(ctx, "missing", agents.Thread, "1", ReviewSubmission{Action: ReviewActionApprove}); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := svc.CreateReview(ctx, "missing", agents.Thread, CreateReviewInput{}); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := svc.SyncBoard(ctx, "missing"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := svc.SyncBoard(ctx, "gt"); err == nil {
		t.Fatal("expected factory error on SyncBoard")
	}
	if _, err := svc.CleanupWorktree(ctx, "", "", false); err == nil {
		t.Fatal("expected worktree cleanup error")
	}

	// 2. Remote board authorizeForConfig with nil accounts store.
	reg2 := NewRegistry()
	_ = reg2.Register(SourceGitea, func(BoardConfig) (Backend, error) { return &fakeBackend{}, nil })
	svc2, err := NewService(ServiceOptions{DataDir: t.TempDir(), Registry: reg2})
	if err != nil {
		t.Fatal(err)
	}
	_ = svc2.configs.Save([]BoardConfig{{ID: "gt", Name: "GT", Source: SourceGitea, BaseURL: "https://git.example.com", Repo: "a/b"}})
	if _, _, _, err := svc2.AuthorizeActor("gt", agents.Thread); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for nil accounts store, got %v", err)
	}

	// 3. Corrupt RuntimeStore state.json triggers Runtime() errors.
	corruptDir := t.TempDir()
	svc3, err := NewService(ServiceOptions{DataDir: corruptDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc3.SaveBoard(BoardConfig{ID: "local", Name: "Local", Source: SourceLocal})
	statePath := filepath.Join(corruptDir, "boards", "local", "state.json")
	_ = os.MkdirAll(filepath.Dir(statePath), 0o700)
	_ = os.WriteFile(statePath, []byte("{corrupt"), 0o600)
	if _, err := svc3.GetBoard("local"); err == nil {
		t.Fatal("expected Runtime error on GetBoard")
	}
	if _, err := svc3.GetItem("local", "1"); err == nil {
		t.Fatal("expected Runtime error on GetItem")
	}
	if _, err := svc3.SyncBoard(ctx, "local"); err == nil {
		t.Fatal("expected Runtime error on SyncBoard")
	}

	// 4. Read-only state.json dir triggers UpdateSync error in SyncBoard and NewService migration.
	roDir := t.TempDir()
	svc4, err := NewService(ServiceOptions{DataDir: roDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc4.SaveBoard(BoardConfig{ID: "local", Name: "Local", Source: SourceLocal})
	rt4, _ := svc4.Runtime("local")
	_ = os.Chmod(filepath.Dir(rt4.Path()), 0o500)
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(rt4.Path()), 0o700) })
	if _, err := svc4.SyncBoard(ctx, "local"); err == nil {
		t.Fatal("expected UpdateSync write error")
	}

	// 5. Read-only boards.json dir triggers SaveBoard / SaveRule / ToggleRule Upsert errors.
	roCfgDir := t.TempDir()
	svc5, err := NewService(ServiceOptions{DataDir: roCfgDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc5.SaveBoard(BoardConfig{
		ID: "local", Name: "Local", Source: SourceLocal,
		Rules: []TriggerRule{{ID: "r1", Event: EventComment, AgentID: agents.Thread, Prompt: "p"}},
	})
	_ = os.Chmod(filepath.Dir(svc5.configs.Path()), 0o500)
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(svc5.configs.Path()), 0o700) })
	if _, err := svc5.SaveBoard(BoardConfig{ID: "local2", Name: "Local 2", Source: SourceLocal}); err == nil {
		t.Fatal("expected SaveBoard write error")
	}
	if _, err := svc5.SaveRule("local", TriggerRule{ID: "r2", Event: EventComment, AgentID: agents.Thread, Prompt: "p"}); err == nil {
		t.Fatal("expected SaveRule write error")
	}
	if _, err := svc5.ToggleRule("local", "r1", true); err == nil {
		t.Fatal("expected ToggleRule write error")
	}

	// 6. NewService migration Runtime/UpdateSync error paths.
	migDir := t.TempDir()
	legacyPath := filepath.Join(migDir, "board.json")
	_ = os.WriteFile(legacyPath, []byte(`{"next":1,"tickets":[{"id":1,"title":"T","text":"B","column":"new"}]}`), 0o600)
	// Put a corrupt state.json at boards/local/state.json before NewService.
	corruptState := filepath.Join(migDir, "boards", "local", "state.json")
	_ = os.MkdirAll(filepath.Dir(corruptState), 0o700)
	_ = os.WriteFile(corruptState, []byte("{bad"), 0o600)
	if _, err := NewService(ServiceOptions{DataDir: migDir, LegacyBoardPath: legacyPath, Registry: reg}); err == nil {
		t.Fatal("expected Runtime open error during migration")
	}

	migDir2 := t.TempDir()
	legacyPath2 := filepath.Join(migDir2, "board.json")
	_ = os.WriteFile(legacyPath2, []byte(`{"next":1,"tickets":[{"id":1,"title":"T","text":"B","column":"new"}]}`), 0o600)
	_ = os.MkdirAll(filepath.Join(migDir2, "boards"), 0o700)
	localBoardDir := filepath.Join(migDir2, "boards", "local")
	_ = os.MkdirAll(localBoardDir, 0o500)
	t.Cleanup(func() { _ = os.Chmod(localBoardDir, 0o700) })
	if _, err := NewService(ServiceOptions{DataDir: migDir2, LegacyBoardPath: legacyPath2, Registry: reg}); err == nil {
		t.Fatal("expected UpdateSync error during migration")
	}
}
