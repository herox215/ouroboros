package board

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/agents"
	"ouroboros/internal/assistant"
	store "ouroboros/internal/board"
	"ouroboros/internal/board/local"
	"ouroboros/internal/credentials"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/internal/session"
	"ouroboros/internal/worktree"
	"ouroboros/plugin"
)

type fakeSessions struct {
	mu          sync.Mutex
	works       []session.Work
	steered     []string
	notified    []string
	tellOK      bool
	runErr      error
	notifyErr   error
	nextID      int
	resultChans []chan session.ScheduledResult
}

func (f *fakeSessions) RunWork(_ context.Context, w session.Work) (string, <-chan session.ScheduledResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runErr != nil {
		return "", nil, f.runErr
	}
	f.nextID++
	id := "sess-" + strings.Repeat("0", 4) + string(rune('0'+f.nextID))
	ch := make(chan session.ScheduledResult, 1)
	f.works = append(f.works, w)
	f.resultChans = append(f.resultChans, ch)
	return id, ch, nil
}

func (f *fakeSessions) TellWork(id, text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.tellOK {
		return false
	}
	f.steered = append(f.steered, id+":"+text)
	return true
}

func (f *fakeSessions) Notify(_ context.Context, title, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notifyErr != nil {
		return f.notifyErr
	}
	f.notified = append(f.notified, title+": "+text)
	return nil
}

type stubReviewBackend struct {
	mu      sync.Mutex
	lanes   []store.Lane
	items   []store.Item
	events  []store.BoardEvent
	syncErr error
	diff    store.ReviewDiff
	cmts    []store.ReviewComment
	cmtsErr error
	subErr  error
	crErr   error
}

func (s *stubReviewBackend) Sync(_ context.Context, cursor store.SyncCursor) (store.SyncResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.syncErr != nil {
		return store.SyncResult{}, s.syncErr
	}
	ev := slices.Clone(s.events)
	s.events = nil
	next := cursor.Clone()
	next.ETag = "v1"
	return store.SyncResult{Lanes: s.lanes, Items: s.items, Events: ev, Cursor: next, Changed: true}, nil
}

func (s *stubReviewBackend) Create(_ context.Context, actor store.Actor, in store.CreateInput) (store.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := store.Item{ID: "99", Key: "r#99", Title: in.Title, Body: in.Body, LaneID: in.LaneID, Author: actor.Handle}
	s.items = append(s.items, it)
	return it, nil
}

func (s *stubReviewBackend) Edit(_ context.Context, _ store.Actor, itemID string, patch store.EditPatch) (store.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.items {
		if s.items[i].ID == itemID {
			if patch.Title != nil {
				s.items[i].Title = *patch.Title
			}
			return s.items[i], nil
		}
	}
	return store.Item{}, store.ErrItemNotFound
}

func (s *stubReviewBackend) Move(_ context.Context, _ store.Actor, itemID, laneID string) (store.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.items {
		if s.items[i].ID == itemID {
			s.items[i].LaneID = laneID
			return s.items[i], nil
		}
	}
	return store.Item{}, store.ErrItemNotFound
}

func (s *stubReviewBackend) Comment(_ context.Context, actor store.Actor, _ string, body string) (store.ItemComment, error) {
	return store.ItemComment{ID: "c-1", Author: actor.Handle, Body: body}, nil
}

func (s *stubReviewBackend) GetReviewDiff(_ context.Context, _ store.Actor, reviewID string) (store.ReviewDiff, error) {
	d := s.diff
	d.ReviewID = reviewID
	return d, nil
}

func (s *stubReviewBackend) ListReviewComments(_ context.Context, _ store.Actor, _ string) ([]store.ReviewComment, error) {
	if s.cmtsErr != nil {
		return nil, s.cmtsErr
	}
	return s.cmts, nil
}

func (s *stubReviewBackend) SubmitReview(_ context.Context, _ store.Actor, _ string, _ store.ReviewSubmission) error {
	return s.subErr
}

func (s *stubReviewBackend) CreateReview(_ context.Context, _ store.Actor, in store.CreateReviewInput) (store.LinkedReview, error) {
	if s.crErr != nil {
		return store.LinkedReview{}, s.crErr
	}
	return store.LinkedReview{ID: "pr-42", Number: 42, Title: in.Title, HeadBranch: in.HeadBranch, BaseBranch: in.BaseBranch, State: store.ReviewOpen}, nil
}

func initGitRepo(t *testing.T, dir string) string {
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
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644)
	run("add", ".")
	run("commit", "-m", "init")
	return dir
}

func findTool(t *testing.T, list []plugin.Tool, name string) plugin.Tool {
	t.Helper()
	for _, tl := range list {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found", name)
	return plugin.Tool{}
}

func callTool(t *testing.T, tl plugin.Tool, args any) (string, error) {
	t.Helper()
	b, _ := json.Marshal(args)
	return tl.Run(context.Background(), b)
}

func TestEngineMentionsWarmWindowRulesWorktreesAndCleanup(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	repoDir := initGitRepo(t, filepath.Join(dir, "repo"))
	wtMgr := worktree.New(filepath.Join(dir, "worktrees"))

	agStore := agents.Open(filepath.Join(dir, "agents.json"))
	dev, err := agStore.Create(agents.Agent{Name: "Dev", Description: "codes"})
	if err != nil {
		t.Fatal(err)
	}

	reg := store.NewRegistry()
	_ = local.Register(reg, dir)

	svc, err := store.NewService(store.ServiceOptions{
		DataDir:     dir,
		Registry:    reg,
		Agents:      agStore,
		Worktrees:   wtMgr,
		ProfileName: func() string { return "Ouro" },
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = svc.SaveBoard(store.BoardConfig{
		ID:             "local",
		Name:           "Local",
		Source:         store.SourceLocal,
		Workspace:      repoDir,
		ListenMentions: true,
		Rules: []store.TriggerRule{
			{ID: "r-ready", Name: "On Ready", Enabled: true, Event: store.EventLaneEnter, LaneID: store.Ready, AgentID: dev.ID, Prompt: "implement this"},
			{ID: "r-off", Name: "Disabled", Enabled: false, Event: store.EventComment, AgentID: dev.ID, Prompt: "ignored"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	fs := &fakeSessions{tellOK: true}
	var logs []string
	eng := newEngine(svc, fs, func() []string { return []string{"read", assistant.ToolUserQuestion} }, func(f string, a ...any) {
		logs = append(logs, f)
	})
	eng.now = func() time.Time { return now }
	eng.every = 10 * time.Millisecond

	// Initial sync + create item.
	ctx := context.Background()
	_, _ = svc.SyncBoard(ctx, "local")
	item, err := svc.CreateItem(ctx, "local", agents.Thread, store.CreateInput{Title: "Add feature", Body: "details", LaneID: store.New})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc.SyncBoard(ctx, "local")

	// 1. Self-comment mentioning @dev authored by dev must NOT self-trigger!
	_, err = svc.CommentItem(ctx, "local", dev.ID, item.ID, "hey @dev self ping")
	if err != nil {
		t.Fatal(err)
	}
	eng.syncAll(ctx)
	if len(fs.works) != 0 {
		t.Fatalf("expected self-comment to be skipped, got %d works", len(fs.works))
	}

	// 2. Comment by thread mentioning @dev starts a fresh session with isolated worktree!
	_, err = svc.CommentItem(ctx, "local", agents.Thread, item.ID, "please look @dev")
	if err != nil {
		t.Fatal(err)
	}
	eng.syncAll(ctx)
	if len(fs.works) != 1 {
		t.Fatalf("expected 1 work session started, got %d", len(fs.works))
	}
	if fs.works[0].Directory == "" || fs.works[0].Directory == repoDir {
		t.Fatalf("expected isolated worktree directory, got %q", fs.works[0].Directory)
	}
	if slices.Contains(fs.works[0].Tools, assistant.ToolUserQuestion) {
		t.Fatal("worker tools must exclude ask_user_question")
	}
	if !eng.apart("sess-00001") {
		t.Fatal("expected board session to be tracked by apart()")
	}
	// Finish first session so summary is recorded.
	fs.resultChans[0] <- session.ScheduledResult{Text: "First run done\nmore"}
	eng.wg.Wait()

	// 3. Within 30-min warm window, another @dev mention steers the warm session!
	now = now.Add(10 * time.Minute)
	_, _ = svc.CommentItem(ctx, "local", agents.Thread, item.ID, "follow up @dev")
	eng.syncAll(ctx)
	if len(fs.steered) != 1 || len(fs.works) != 1 {
		t.Fatalf("expected warm session steered (steered=%d, works=%d)", len(fs.steered), len(fs.works))
	}

	// 4. After >30 min warm window expires, moving to Ready triggers rule -> fresh session with prevSummary!
	now = now.Add(35 * time.Minute)
	_, _ = svc.MoveItem(ctx, "local", agents.Thread, item.ID, store.Ready)
	eng.syncAll(ctx)
	if len(fs.works) != 2 {
		t.Fatalf("expected fresh session after warm window expiry, got %d", len(fs.works))
	}
	if !strings.Contains(fs.works[1].Text, "First run done") {
		t.Fatalf("expected previous run summary in fresh snapshot, got:\n%s", fs.works[1].Text)
	}
	fs.resultChans[1] <- session.ScheduledResult{Err: errors.New("tool err")}
	eng.wg.Wait()

	// 5. @ouro mention by dev notifies main thread!
	_, _ = svc.CommentItem(ctx, "local", dev.ID, item.ID, "hey @ouro check this")
	eng.syncAll(ctx)
	if len(fs.notified) != 1 || !strings.Contains(fs.notified[0], "Add feature") {
		t.Fatalf("expected thread notification, got %v", fs.notified)
	}

	// 6. Moving item to terminal lane (Done) auto-cleans clean worktree on sync!
	_, _ = svc.MoveItem(ctx, "local", agents.Thread, item.ID, store.Done)
	eng.syncAll(ctx)
	wts, _ := wtMgr.List("local")
	if len(wts) != 0 {
		t.Fatalf("expected clean worktree auto-removed on terminal lane, still have %+v", wts)
	}

	// 7. Start/stop background loop idempotently.
	eng.start()
	eng.start()
	time.Sleep(25 * time.Millisecond)
	eng.stop()
	eng.stop()
}

func TestThreadToolsWorkerToolsAndScreen(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)

	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":7,"login":"bot","full_name":"Bot"}`))
	}))
	defer forge.Close()

	creds := credentials.Open(dir)
	accStore := accounts.NewStoreWithClient(creds, forge.Client())
	acc, err := accStore.Add(context.Background(), accounts.AddInput{Name: "Bot", Platform: accounts.PlatformGitea, BaseURL: forge.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	agStore := agents.Open(filepath.Join(dir, "agents.json"))
	_ = agStore.Update(agents.Thread, agents.Change{Accounts: &[]string{acc.ID}})

	stub := &stubReviewBackend{
		lanes: store.DefaultLocalLanes(),
		items: []store.Item{{
			ID: "1", Key: "gt#1", BoardID: "gt", Title: "PR Item", Body: "body", LaneID: store.Progress, Author: "@alice",
			Labels: []string{"bug"}, URL: "https://example.com/1", Created: now.Add(-2 * time.Hour), Updated: now.Add(-5 * time.Minute),
			Reviews: []store.LinkedReview{{ID: "pr-1", Number: 1, Title: "Fix", State: store.ReviewOpen, HeadBranch: "fix/1", BaseBranch: "main", CheckState: store.CheckSuccess}},
			Comments: []store.ItemComment{
				{ID: "c1", Author: "@alice", Body: "comment", Created: now.Add(-3 * time.Minute)},
			},
		}},
		diff: store.ReviewDiff{
			BaseSHA: "aaa", HeadSHA: "bbb", Patch: "+hello",
			Files: []store.ReviewFileDiff{{Path: "a.go", Status: "modified"}},
		},
		cmts: []store.ReviewComment{{ID: "rc1", Author: "alice", Path: "a.go", Line: 5, Body: "nit"}},
	}

	reg := store.NewRegistry()
	_ = local.Register(reg, dir)
	_ = reg.Register(store.SourceGitea, func(store.BoardConfig) (store.Backend, error) { return stub, nil })

	svc, err := store.NewService(store.ServiceOptions{
		DataDir:     dir,
		Registry:    reg,
		Accounts:    accStore,
		Agents:      agStore,
		ProfileName: func() string { return "Ouro" },
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeSessions{tellOK: true}
	eng := newEngine(svc, fs, nil, nil)
	eng.now = func() time.Time { return now }

	tools := eng.threadTools()

	// Empty state: board_list, screen, board_read error.
	if out, err := callTool(t, findTool(t, tools, ToolBoardList), struct{}{}); err != nil || !strings.Contains(out, "No boards") {
		t.Fatalf("board_list empty: %q, %v", out, err)
	}
	scr := eng.screen()
	if body, err := scr.Body(context.Background()); err != nil || !strings.Contains(body, "No boards") {
		t.Fatalf("screen empty: %q, %v", body, err)
	}
	// Screen actions on empty boards return no error.
	for _, act := range scr.Actions {
		if _, err := act.Run(context.Background()); err != nil {
			t.Fatalf("empty screen action %s: %v", act.Name, err)
		}
	}
	if _, err := callTool(t, findTool(t, tools, ToolBoardRead), boardReadArgs{}); !errors.Is(err, store.ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}

	// ticket_create auto-creates default "local" board!
	if out, err := callTool(t, findTool(t, tools, ToolTicketCreate), ticketCreateArgs{Title: "First", Body: "hello"}); err != nil || !strings.Contains(out, "Created") {
		t.Fatalf("ticket_create: %q, %v", out, err)
	}
	_, _ = svc.SyncBoard(context.Background(), "local")

	// Add remote board "gt" and sync it.
	_, err = svc.SaveBoard(store.BoardConfig{ID: "gt", Name: "Gitea", Source: store.SourceGitea, BaseURL: forge.URL, Repo: "acme/app", ReadAccount: acc.ID, ListenMentions: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc.SyncBoard(context.Background(), "gt")

	if out, err := callTool(t, findTool(t, tools, ToolBoardList), struct{}{}); err != nil || !strings.Contains(out, "acme/app") {
		t.Fatalf("board_list: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRead), boardReadArgs{Board: "gt", Lane: store.Progress, HasReview: true}); err != nil || !strings.Contains(out, "PR Item") {
		t.Fatalf("board_read filtered: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRead), boardReadArgs{Board: "gt", Lane: store.Done}); err != nil || !strings.Contains(out, "No items") {
		t.Fatalf("board_read empty lane: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRead), boardReadArgs{Board: "gt", Ticket: "1"}); err != nil || !strings.Contains(out, "Linked Reviews") {
		t.Fatalf("board_read detail: %q, %v", out, err)
	}

	newTitle := "Renamed"
	if out, err := callTool(t, findTool(t, tools, ToolTicketEdit), ticketEditArgs{Ticket: "1", Title: &newTitle}); err != nil || !strings.Contains(out, "Updated") {
		t.Fatalf("ticket_edit: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolTicketMove), ticketMoveArgs{Ticket: "1", Lane: store.Ready}); err != nil || !strings.Contains(out, "Moved") {
		t.Fatalf("ticket_move: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolTicketComment), ticketCommentArgs{Ticket: "1", Body: "hi"}); err != nil || !strings.Contains(out, "Posted comment") {
		t.Fatalf("ticket_comment: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolReviewRead), reviewReadArgs{Board: "gt", Review: "pr-1"}); err != nil || !strings.Contains(out, "a.go:5") {
		t.Fatalf("review_read: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolReviewSubmit), reviewSubmitArgs{Board: "gt", Review: "pr-1", Action: store.ReviewActionApprove, Body: "LGTM"}); err != nil || !strings.Contains(out, "Submitted") {
		t.Fatalf("review_submit: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolReviewCreate), reviewCreateArgs{Board: "gt", Ticket: "1", Title: "PR", HeadBranch: "feat", BaseBranch: "main"}); err != nil || !strings.Contains(out, "Opened review") {
		t.Fatalf("review_create: %q, %v", out, err)
	}

	// board_run (first starts fresh, second steers warm).
	if out, err := callTool(t, findTool(t, tools, ToolBoardRun), boardRunArgs{Board: "gt", Ticket: "1", Prompt: "check"}); err != nil || !strings.Contains(out, "Started session") {
		t.Fatalf("board_run fresh: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRun), boardRunArgs{Board: "gt", Ticket: "1", Prompt: "more"}); err != nil || !strings.Contains(out, "Continued warm") {
		t.Fatalf("board_run warm: %q, %v", out, err)
	}
	fs.resultChans[0] <- session.ScheduledResult{Text: "ok"}
	eng.wg.Wait()

	// Rule tools CRUD.
	if out, err := callTool(t, findTool(t, tools, ToolBoardRuleList), ruleListArgs{Board: "gt"}); err != nil || !strings.Contains(out, "No trigger rules") {
		t.Fatalf("rule_list empty: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRuleSave), ruleSaveArgs{Board: "gt", ID: "r1", Name: "R1", Enabled: true, Event: store.EventComment, Agent: agents.Thread, Prompt: "go"}); err != nil || !strings.Contains(out, "Saved rule") {
		t.Fatalf("rule_save: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRuleList), ruleListArgs{Board: "gt"}); err != nil || !strings.Contains(out, "r1") {
		t.Fatalf("rule_list: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRuleToggle), ruleToggleArgs{Board: "gt", RuleID: "r1", Enabled: false}); err != nil || !strings.Contains(out, "enabled=false") {
		t.Fatalf("rule_toggle: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, tools, ToolBoardRuleDelete), ruleDeleteArgs{Board: "gt", RuleID: "r1"}); err != nil || !strings.Contains(out, "Deleted rule") {
		t.Fatalf("rule_delete: %q, %v", out, err)
	}

	// Worker tools bound to (gt, thread).
	wTools := eng.workerTools("gt", agents.Thread)
	if out, err := callTool(t, findTool(t, wTools, ToolBoardRead), boardReadArgs{Ticket: "1"}); err != nil || !strings.Contains(out, "PR Item") {
		t.Fatalf("worker board_read: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, wTools, ToolTicketEdit), ticketEditArgs{Ticket: "1", Title: &newTitle}); err != nil || !strings.Contains(out, "Updated") {
		t.Fatalf("worker ticket_edit: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, wTools, ToolTicketMove), ticketMoveArgs{Ticket: "1", Lane: store.Done}); err != nil || !strings.Contains(out, "Moved") {
		t.Fatalf("worker ticket_move: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, wTools, ToolTicketComment), ticketCommentArgs{Ticket: "1", Body: "w"}); err != nil || !strings.Contains(out, "Posted") {
		t.Fatalf("worker ticket_comment: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, wTools, ToolReviewRead), reviewReadArgs{Review: "pr-1"}); err != nil || !strings.Contains(out, "+hello") {
		t.Fatalf("worker review_read: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, wTools, ToolReviewSubmit), reviewSubmitArgs{Review: "pr-1", Action: store.ReviewActionApprove}); err != nil || !strings.Contains(out, "Submitted") {
		t.Fatalf("worker review_submit: %q, %v", out, err)
	}
	if out, err := callTool(t, findTool(t, wTools, ToolReviewCreate), reviewCreateArgs{Title: "WPR", HeadBranch: "a", BaseBranch: "b"}); err != nil || !strings.Contains(out, "Opened") {
		t.Fatalf("worker review_create: %q, %v", out, err)
	}

	// Screen rendering & actions with populated boards.
	if body, err := scr.Body(context.Background()); err != nil || !strings.Contains(body, "Gitea") {
		t.Fatalf("screen body: %q, %v", body, err)
	}
	for _, act := range scr.Actions {
		if _, err := act.Run(context.Background()); err != nil {
			t.Fatalf("screen action %s: %v", act.Name, err)
		}
	}

	// Invalid JSON decode error on makeTool.
	if _, err := findTool(t, tools, ToolTicketCreate).Run(context.Background(), json.RawMessage("{bad")); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestPluginWiringAndHelpers(t *testing.T) {
	dir := home.Dir(t.TempDir())
	wt := worktree.New(filepath.Join(string(dir), "wt"))

	// Start board.Plugin in a real kernel with fake session.Service & assistant.Builder providers.
	k := kernel.New()
	svc := session.New(nil)
	stubDeps := plugin.NewService("deps", func(_ *plugin.Context, _ struct{}) (struct {
		S *session.Service
		B assistant.Builder
	}, error) {
		return struct {
			S *session.Service
			B assistant.Builder
		}{S: svc, B: assistant.Builder{}}, nil
	})
	if err := k.Start(stubDeps, Plugin(dir, wt)); err != nil {
		t.Fatalf("kernel.Start: %v", err)
	}
	defer k.Stop()

	svcs := plugin.All[*store.Service](k.Context())
	if len(svcs) != 1 || svcs[0].Worktrees() != wt {
		t.Fatalf("expected *board.Service contributed, got %+v", svcs)
	}
	if svcs[0].ProfileName() != "" {
		t.Fatalf("expected empty profile name, got %q", svcs[0].ProfileName())
	}

	// Plugin error when legacy board.json is corrupt.
	badDir := home.Dir(t.TempDir())
	_ = os.WriteFile(badDir.Board(), []byte("{corrupt"), 0o600)
	k2 := kernel.New()
	if err := k2.Start(stubDeps, Plugin(badDir, nil)); err == nil {
		t.Fatal("expected error for corrupt legacy board.json")
	}

	// Helper unit coverage.
	if got := clip("hello world", 5); got != "hello […]" {
		t.Fatalf("clip = %q", got)
	}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if ago(time.Time{}, now) != "never" || ago(now.Add(-10*time.Second), now) != "just now" ||
		ago(now.Add(-5*time.Minute), now) != "5m ago" || ago(now.Add(-3*time.Hour), now) != "3h ago" ||
		ago(now.Add(-72*time.Hour), now) != "3d ago" {
		t.Fatal("ago formatting mismatch")
	}
	if remoteCloneURL(store.BoardConfig{Source: store.SourceLocal}) != "" {
		t.Fatal("local should have empty clone url")
	}
	if got := remoteCloneURL(store.BoardConfig{Source: store.SourceGitHub, Repo: "a/b"}); got != "https://github.com/a/b.git" {
		t.Fatalf("github clone url = %q", got)
	}
	if got := remoteCloneURL(store.BoardConfig{Source: store.SourceGitLab, Repo: "a/b"}); got != "https://gitlab.com/a/b.git" {
		t.Fatalf("gitlab clone url = %q", got)
	}
	if got := preferredBranch(store.Item{Reviews: []store.LinkedReview{{State: store.ReviewOpen, HeadBranch: "feat/x"}}}); got != "feat/x" {
		t.Fatalf("preferredBranch = %q", got)
	}
	if got := preferredBranch(store.Item{}); got != "" {
		t.Fatalf("expected empty branch, got %q", got)
	}
	if !hasActiveSession(map[string]store.AgentSession{"a": {ItemID: "1", Active: true}}, "1") {
		t.Fatal("expected active session")
	}
	// toolNames helper with a builder that has a tool.
	bldr := assistant.Builder{Tools: func() []plugin.Tool { return []plugin.Tool{{Name: "read"}} }}
	if got := toolNames(bldr)(); !slices.Contains(got, "read") {
		t.Fatalf("toolNames = %v", got)
	}
}

func TestEngineErrorAndEdgePaths(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

	// 1. Prompt & view edge cases (empty Key, linked review in mentionNotify,
	//    protected worktree, active session in itemLine, orphan lane item).
	cfg := store.BoardConfig{ID: "b1", Name: "B1", Source: store.SourceLocal}
	itNoKey := store.Item{
		ID: "5", Title: "NoKey", LaneID: "orphan",
		Reviews: []store.LinkedReview{{ID: "r1", Number: 3, Title: "Fix", State: store.ReviewOpen, CheckState: store.CheckPending, HeadBranch: "b"}},
	}
	view := store.BoardView{
		Config: cfg,
		Lanes:  store.DefaultLocalLanes(),
		Items:  []store.Item{itNoKey},
		Worktrees: map[string]store.WorktreeState{
			"5": {ItemID: "5", Path: "/wt/5", Branch: "ouro/ticket-5", Protected: true, ProtectionReason: "dirty"},
		},
		Sessions: map[string]store.AgentSession{
			"5:dev": {SessionID: "abcdef1234", ItemID: "5", AgentID: "dev", Active: true},
		},
	}
	if s := mentionNotifyText(cfg, itNoKey, store.BoardEvent{Author: "bob", Text: "hi"}, "rule"); !strings.Contains(s, "#5") || !strings.Contains(s, "Linked PR/MR") {
		t.Fatalf("mentionNotifyText = %q", s)
	}
	if s := steerMessage(cfg, itNoKey, "go"); !strings.Contains(s, "#5") {
		t.Fatalf("steerMessage = %q", s)
	}
	if s := sessionSnapshotText(cfg, itNoKey, "/wt/5", "b", "", "go", "", now); !strings.Contains(s, "#5") {
		t.Fatalf("sessionSnapshotText = %q", s)
	}
	if ordered := itemsInOrder(view.Lanes, view.Items); len(ordered) != 1 || ordered[0].ID != "5" {
		t.Fatalf("itemsInOrder orphan = %+v", ordered)
	}
	if s := itemLine(itNoKey, view, now); !strings.Contains(s, "[protected]") || !strings.Contains(s, "active:dev") {
		t.Fatalf("itemLine = %q", s)
	}
	if s := itemDetail(itNoKey, view, now); !strings.Contains(s, "[protected: dirty]") {
		t.Fatalf("itemDetail = %q", s)
	}

	// 2. Engine sync/dispatch/worktree/cleanup error paths.
	dir := t.TempDir()
	stub := &stubReviewBackend{
		lanes: store.DefaultLocalLanes(),
		items: []store.Item{{ID: "1", Key: "b#1", Title: "T", LaneID: store.Done}},
	}
	reg := store.NewRegistry()
	_ = reg.Register(store.SourceLocal, func(store.BoardConfig) (store.Backend, error) { return stub, nil })
	wtMgr := worktree.New(filepath.Join(dir, "wt"))
	svc, err := store.NewService(store.ServiceOptions{
		DataDir:   dir,
		Registry:  reg,
		Worktrees: wtMgr,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc.SaveBoard(store.BoardConfig{
		ID: "b1", Name: "B1", Source: store.SourceLocal, Workspace: "/nonexistent/not-a-repo", ListenMentions: true,
		Rules: []store.TriggerRule{{ID: "r1", Enabled: true, Event: store.EventComment, AgentID: agents.Thread, Prompt: "go"}},
	})
	fs := &fakeSessions{notifyErr: errors.New("notify boom"), runErr: errors.New("run boom")}
	var logged []string
	eng := newEngine(svc, fs, nil, func(f string, a ...any) { logged = append(logged, f) })
	eng.now = func() time.Time { return now }

	// Sync error.
	stub.syncErr = errors.New("sync boom")
	eng.syncAll(ctx)
	if len(logged) == 0 {
		t.Fatal("expected sync error logged")
	}
	stub.syncErr = nil

	// Duplicate event dedup + missing item event + self-rule skip + notify error + dispatch error.
	evMissing := store.BoardEvent{Kind: store.EventComment, BoardID: "b1", ItemID: "missing", CommentID: "c0", Text: "hi"}
	evSelf := store.BoardEvent{Kind: store.EventComment, BoardID: "b1", ItemID: "1", CommentID: "c1", Author: "@thread", Text: "self"}
	evReal := store.BoardEvent{Kind: store.EventComment, BoardID: "b1", ItemID: "1", CommentID: "c2", Author: "alice", Text: "hey @thread"}
	stub.events = []store.BoardEvent{evMissing, evSelf, evReal, evReal}
	eng.syncAll(ctx)

	// isSelf with unknown agent returns false.
	if eng.isSelf("b1", "no-such-agent", evReal) {
		t.Fatal("expected isSelf false on auth error")
	}
	// dispatch to non-thread agent fails -> logged.
	eng.dispatch(ctx, store.BoardConfig{ID: "b1", Source: store.SourceLocal}, stub.items[0], evReal, "no-such-agent", "r", "p")

	// runOrContinueSession errors: auth error, EnsureRepo error, Acquire error, RunWork error.
	if _, _, err := eng.runOrContinueSession(ctx, store.BoardConfig{ID: "b1", Source: store.SourceLocal}, stub.items[0], "no-such-agent", "p"); err == nil {
		t.Fatal("expected auth error")
	}
	if _, _, err := eng.runOrContinueSession(ctx, store.BoardConfig{ID: "b1", Source: store.SourceLocal, Workspace: "/nonexistent/repo"}, stub.items[0], agents.Thread, "p"); err == nil {
		t.Fatal("expected EnsureRepo error")
	}
	repoDir := initGitRepo(t, filepath.Join(dir, "repo"))
	// Invalid TicketKey (empty ID) causes Acquire error.
	if _, _, err := eng.runOrContinueSession(ctx, store.BoardConfig{ID: "b1", Source: store.SourceLocal, Workspace: repoDir}, store.Item{ID: ""}, agents.Thread, "p"); err == nil {
		t.Fatal("expected Acquire error")
	}
	// RunWork error.
	if _, _, err := eng.runOrContinueSession(ctx, store.BoardConfig{ID: "b1", Source: store.SourceLocal}, stub.items[0], agents.Thread, "p"); err == nil {
		t.Fatal("expected RunWork error")
	}

	// cleanupTerminalWorktrees: with nil worktrees, and with cleanup error.
	engNoWT := newEngine(&store.Service{}, fs, nil, nil)
	rt, _ := svc.Runtime("b1")
	engNoWT.cleanupTerminalWorktrees(ctx, store.BoardConfig{ID: "b1"}, rt)
	_ = rt.PutWorktree(store.WorktreeState{ItemID: "1", Path: "/wt/1", Branch: "b"})
	// Corrupt wtMgr.Root to trigger CleanupWorktree error.
	wtMgr.Root = ""
	eng.cleanupTerminalWorktrees(ctx, store.BoardConfig{ID: "b1"}, rt)
	wtMgr.Root = filepath.Join(dir, "wt")

	// Empty items renderScreen + resolveBoardID first board (non-"local").
	if s := eng.renderScreen(store.BoardView{Config: cfg}); !strings.Contains(s, "No items") {
		t.Fatalf("renderScreen empty = %q", s)
	}
	if id, err := eng.resolveBoardID("", false); err != nil || id != "b1" {
		t.Fatalf("resolveBoardID first board = %q, %v", id, err)
	}
	// formatBoardRead with HasReview filtering out items without reviews & missing item.
	if out, err := eng.formatBoardRead(boardReadArgs{Board: "b1", HasReview: true}); err != nil || !strings.Contains(out, "No items") {
		t.Fatalf("formatBoardRead has_review empty = %q, %v", out, err)
	}
	if _, err := eng.formatBoardRead(boardReadArgs{Board: "b1", Ticket: "nope"}); !errors.Is(err, store.ErrItemNotFound) {
		t.Fatalf("expected ErrItemNotFound, got %v", err)
	}
	if _, err := eng.formatBoardRead(boardReadArgs{Board: "missing"}); !errors.Is(err, store.ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}

	// Thread & worker tool error branches.
	tools := eng.threadTools()
	wTools := eng.workerTools("b1", agents.Thread)
	stub.cmtsErr = errors.New("cmts err")
	if _, err := callTool(t, findTool(t, tools, ToolReviewRead), reviewReadArgs{Board: "b1", Review: "1"}); err == nil {
		t.Fatal("expected ListReviewComments error")
	}
	stub.cmtsErr = nil
	if _, err := callTool(t, findTool(t, tools, ToolReviewRead), reviewReadArgs{Board: "missing", Review: "1"}); err == nil {
		t.Fatal("expected GetReviewDiff error")
	}
	stub.subErr = errors.New("sub err")
	if _, err := callTool(t, findTool(t, tools, ToolReviewSubmit), reviewSubmitArgs{Board: "b1", Review: "1", Action: store.ReviewActionApprove}); err == nil {
		t.Fatal("expected SubmitReview error")
	}
	if _, err := callTool(t, findTool(t, wTools, ToolReviewSubmit), reviewSubmitArgs{Review: "1", Action: store.ReviewActionApprove}); err == nil {
		t.Fatal("expected worker SubmitReview error")
	}
	stub.subErr = nil
	stub.crErr = errors.New("cr err")
	if _, err := callTool(t, findTool(t, tools, ToolReviewCreate), reviewCreateArgs{Board: "b1", Title: "T", HeadBranch: "a", BaseBranch: "b"}); err == nil {
		t.Fatal("expected CreateReview error")
	}
	if _, err := callTool(t, findTool(t, wTools, ToolReviewCreate), reviewCreateArgs{Title: "T", HeadBranch: "a", BaseBranch: "b"}); err == nil {
		t.Fatal("expected worker CreateReview error")
	}
	stub.crErr = nil

	// Thread tool errors with missing board / item / rule.
	for _, tc := range []struct {
		name string
		args any
	}{
		{ToolTicketCreate, ticketCreateArgs{Board: "missing", Title: "T"}},
		{ToolTicketEdit, ticketEditArgs{Board: "missing", Ticket: "1"}},
		{ToolTicketMove, ticketMoveArgs{Board: "missing", Ticket: "1", Lane: store.Done}},
		{ToolTicketComment, ticketCommentArgs{Board: "missing", Ticket: "1", Body: "x"}},
		{ToolBoardRun, boardRunArgs{Board: "missing", Ticket: "1", Prompt: "p"}},
		{ToolBoardRun, boardRunArgs{Board: "b1", Ticket: "missing", Prompt: "p"}},
		{ToolBoardRun, boardRunArgs{Board: "b1", Ticket: "1", Prompt: "p"}},
		{ToolBoardRuleList, ruleListArgs{Board: "missing"}},
		{ToolBoardRuleSave, ruleSaveArgs{Board: "missing", ID: "r", Event: store.EventComment, Agent: agents.Thread, Prompt: "p"}},
		{ToolBoardRuleToggle, ruleToggleArgs{Board: "missing", RuleID: "r", Enabled: true}},
		{ToolBoardRuleDelete, ruleDeleteArgs{Board: "missing", RuleID: "r"}},
	} {
		if _, err := callTool(t, findTool(t, tools, tc.name), tc.args); err == nil {
			t.Errorf("expected error for thread tool %s(%+v)", tc.name, tc.args)
		}
	}

	// Worker tool errors with missing item/board.
	badWTools := eng.workerTools("missing", agents.Thread)
	for _, tc := range []struct {
		name string
		args any
	}{
		{ToolTicketEdit, ticketEditArgs{Ticket: "1"}},
		{ToolTicketMove, ticketMoveArgs{Ticket: "1", Lane: store.Done}},
		{ToolTicketComment, ticketCommentArgs{Ticket: "1", Body: "x"}},
	} {
		if _, err := callTool(t, findTool(t, badWTools, tc.name), tc.args); err == nil {
			t.Errorf("expected error for worker tool %s", tc.name)
		}
	}

	// Screen syncNow error.
	stub.syncErr = errors.New("sync err")
	scr := eng.screen()
	if _, err := scr.Actions[3].Run(ctx); err == nil {
		t.Fatal("expected sync now error")
	}
	stub.syncErr = nil

	// Corrupt boards.json & state.json & agents.json error paths.
	badCfgDir := t.TempDir()
	agPath := filepath.Join(badCfgDir, "agents.json")
	_ = os.WriteFile(agPath, []byte("{corrupt"), 0o600)
	svcBad, _ := store.NewService(store.ServiceOptions{DataDir: badCfgDir, Registry: reg, Agents: agents.Open(agPath)})
	engBad := newEngine(svcBad, fs, nil, func(string, ...any) {})
	_, _ = svcBad.SaveBoard(store.BoardConfig{ID: "b1", Name: "B1", Source: store.SourceLocal, ListenMentions: true})
	_, _ = svcBad.SyncBoard(ctx, "b1")
	// handleEvent with corrupt agents.json logs error.
	engBad.handleEvent(ctx, store.BoardConfig{ID: "b1", Source: store.SourceLocal, ListenMentions: true}, store.BoardEvent{ItemID: "1", Text: "@dev"})
	// Corrupt boards.json triggers ListBoards error in syncAll, selectedBoardView, resolveBoardID, tools, screen.
	_ = os.WriteFile(filepath.Join(badCfgDir, "boards", "boards.json"), []byte("{corrupt"), 0o600)
	engBad.syncAll(ctx)
	if _, err := engBad.screen().Body(ctx); err == nil {
		t.Fatal("expected screen Body error on corrupt boards.json")
	}
	badTools := engBad.threadTools()
	for _, tc := range []struct {
		name string
		args any
	}{
		{ToolBoardList, struct{}{}},
		{ToolTicketCreate, ticketCreateArgs{Title: "T"}},
		{ToolTicketEdit, ticketEditArgs{Ticket: "1"}},
		{ToolTicketMove, ticketMoveArgs{Ticket: "1", Lane: store.Done}},
		{ToolTicketComment, ticketCommentArgs{Ticket: "1", Body: "x"}},
		{ToolBoardRun, boardRunArgs{Ticket: "1", Prompt: "p"}},
		{ToolBoardRuleList, ruleListArgs{}},
		{ToolBoardRuleSave, ruleSaveArgs{ID: "r", Event: store.EventComment, Agent: agents.Thread, Prompt: "p"}},
		{ToolBoardRuleToggle, ruleToggleArgs{RuleID: "r", Enabled: true}},
		{ToolBoardRuleDelete, ruleDeleteArgs{RuleID: "r"}},
	} {
		if _, err := callTool(t, findTool(t, badTools, tc.name), tc.args); err == nil {
			t.Errorf("expected corrupt boards.json error for %s", tc.name)
		}
	}

	// Corrupt state.json triggers Runtime() error in syncOne, selectedBoardView, runOrContinueSession.
	corruptStateDir := t.TempDir()
	svcCS, _ := store.NewService(store.ServiceOptions{DataDir: corruptStateDir, Registry: reg})
	_, _ = svcCS.SaveBoard(store.BoardConfig{ID: "b1", Name: "B1", Source: store.SourceLocal})
	// SaveBoard succeeded; now corrupt state.json.
	stFile := filepath.Join(corruptStateDir, "boards", "b1", "state.json")
	_ = os.MkdirAll(filepath.Dir(stFile), 0o700)
	_ = os.WriteFile(stFile, []byte("{corrupt"), 0o600)
	engCS := newEngine(svcCS, fs, nil, func(string, ...any) {})
	if _, _, err := engCS.selectedBoardView(); err == nil {
		t.Fatal("expected selectedBoardView Runtime error")
	}
	if _, _, err := engCS.runOrContinueSession(ctx, store.BoardConfig{ID: "b1", Source: store.SourceLocal}, store.Item{ID: "1"}, agents.Thread, "p"); err == nil {
		t.Fatal("expected runOrContinueSession Runtime error")
	}

	// resolveBoardID SaveBoard error when local source is not registered.
	svcNoLocal, _ := store.NewService(store.ServiceOptions{DataDir: t.TempDir(), Registry: store.NewRegistry()})
	engNoLocal := newEngine(svcNoLocal, fs, nil, nil)
	if _, err := engNoLocal.resolveBoardID("", true); err == nil {
		t.Fatal("expected SaveBoard error when local not registered")
	}
}
