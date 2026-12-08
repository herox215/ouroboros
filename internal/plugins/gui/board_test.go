package gui

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	store "ouroboros/internal/board"
	"ouroboros/internal/board/local"
	"ouroboros/internal/config"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/internal/web"
	"ouroboros/plugin"
)

var boardEpoch = time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)

type stubBoardAPI struct {
	boards  []store.BoardConfig
	views   map[string]store.BoardView
	listErr error
	viewErr map[string]error
}

func (s *stubBoardAPI) ListBoards(context.Context) ([]store.BoardConfig, error) {
	return s.boards, s.listErr
}

func (s *stubBoardAPI) GetBoard(_ context.Context, boardID string) (store.BoardView, error) {
	if err := s.viewErr[boardID]; err != nil {
		return store.BoardView{}, err
	}
	return s.views[boardID], nil
}

func (s *stubBoardAPI) SaveBoard(_ context.Context, cfg store.BoardConfig) (store.BoardConfig, error) {
	return cfg, nil
}
func (s *stubBoardAPI) DeleteBoard(context.Context, string) error { return nil }
func (s *stubBoardAPI) SyncBoard(context.Context, string) (store.SyncResult, error) {
	return store.SyncResult{}, nil
}
func (s *stubBoardAPI) GetItem(context.Context, string, string) (store.Item, error) {
	return store.Item{}, nil
}
func (s *stubBoardAPI) ListRules(context.Context, string) ([]store.TriggerRule, error) {
	return nil, nil
}
func (s *stubBoardAPI) SaveRule(_ context.Context, _ string, rule store.TriggerRule) (store.TriggerRule, error) {
	return rule, nil
}
func (s *stubBoardAPI) ToggleRule(_ context.Context, _, _ string, _ bool) (store.TriggerRule, error) {
	return store.TriggerRule{}, nil
}
func (s *stubBoardAPI) DeleteRule(context.Context, string, string) error { return nil }
func (s *stubBoardAPI) ListAccounts(context.Context) ([]accounts.Account, error) {
	return nil, nil
}
func (s *stubBoardAPI) AddAccount(context.Context, accounts.AddInput) (accounts.Account, error) {
	return accounts.Account{}, nil
}
func (s *stubBoardAPI) RenameAccount(context.Context, string, string) (accounts.Account, error) {
	return accounts.Account{}, nil
}
func (s *stubBoardAPI) RemoveAccount(context.Context, string) error { return nil }

func newTestBoardService(t *testing.T, dir home.Dir) (*store.Service, string) {
	t.Helper()
	fakeForge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/user" && r.Header.Get("Authorization") == "token good-token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":42,"login":"coder-bot","full_name":"Coder Bot"}`))
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(fakeForge.Close)

	accStore := accounts.NewStoreWithClient(dir.Credentials(), fakeForge.Client())
	reg := store.NewRegistry()
	if err := local.Register(reg, string(dir)); err != nil {
		t.Fatal(err)
	}
	svc, err := store.NewService(store.ServiceOptions{
		DataDir:     string(dir),
		Registry:    reg,
		Accounts:    accStore,
		Agents:      dir.Agents(),
		ProfileName: func() string { return "Luna" },
		Now:         func() time.Time { return boardEpoch },
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc, fakeForge.URL
}

func TestWindowBoardRulesAndAccountsViaService(t *testing.T) {
	dir := home.Dir(t.TempDir())
	svc, forgeURL := newTestBoardService(t, dir)
	p := &profile{dir: dir, boards: func() boardAPI { return serviceBoardAPI{svc: svc} }}
	w := newWindow(p, "Luna")
	t.Cleanup(w.Close)

	// Empty state before any board is saved.
	emptyList, err := w.Boards()
	if err != nil || len(emptyList) != 0 {
		t.Fatalf("empty boards: %+v, %v", emptyList, err)
	}
	emptyView, err := w.Board("")
	if err != nil || len(emptyView.Lanes) != 0 || len(emptyView.Items) != 0 {
		t.Fatalf("empty board view: %+v, %v", emptyView, err)
	}
	emptyAccs, err := w.Accounts()
	if err != nil || len(emptyAccs) != 0 {
		t.Fatalf("empty accounts: %+v, %v", emptyAccs, err)
	}

	// Save a local board, sync, create items, and inspect Boards/Board/Ticket.
	saved, err := w.SaveBoard(store.BoardConfig{
		ID:             "local",
		Name:           "Local Work",
		Source:         store.SourceLocal,
		ListenMentions: true,
	})
	if err != nil || saved.ID != "local" {
		t.Fatalf("SaveBoard: %+v, %v", saved, err)
	}
	if _, err := w.SyncBoard("local"); err != nil {
		t.Fatalf("SyncBoard: %v", err)
	}
	it1, err := svc.CreateItem(context.Background(), "local", "thread", store.CreateInput{
		Title:  "Ship v2",
		Body:   "Multi-board UI",
		LaneID: store.New,
	})
	if err != nil {
		t.Fatal(err)
	}
	it2, err := svc.CreateItem(context.Background(), "local", "thread", store.CreateInput{
		Title:  "Done item",
		LaneID: store.Done,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.SyncBoard("local"); err != nil {
		t.Fatalf("SyncBoard 2: %v", err)
	}

	list, err := w.Boards()
	if err != nil || len(list) != 1 || list[0].ID != "local" || list[0].Active != 1 || list[0].Total != 2 {
		t.Fatalf("Boards: %+v, %v", list, err)
	}
	// Empty ID resolves to first board.
	view, err := w.Board("")
	if err != nil || view.Config.ID != "local" || len(view.Lanes) != 5 || len(view.Items) != 2 {
		t.Fatalf("Board(''): %+v, %v", view, err)
	}
	gotItem, err := w.Ticket("local", it1.ID)
	if err != nil || gotItem.Title != "Ship v2" || it2.ID == "" {
		t.Fatalf("Ticket: %+v, %v", gotItem, err)
	}

	// Trigger rules CRUD.
	noRules, err := w.BoardRules("local")
	if err != nil || len(noRules) != 0 {
		t.Fatalf("BoardRules empty: %+v, %v", noRules, err)
	}
	rule, err := w.SaveBoardRule("local", store.TriggerRule{
		ID:      "r1",
		Name:    "Auto triage",
		Enabled: true,
		Event:   store.EventLaneEnter,
		LaneID:  store.New,
		AgentID: "thread",
		Prompt:  "Triage this ticket",
	})
	if err != nil || rule.ID != "r1" {
		t.Fatalf("SaveBoardRule: %+v, %v", rule, err)
	}
	rules, err := w.BoardRules("local")
	if err != nil || len(rules) != 1 || !rules[0].Enabled {
		t.Fatalf("BoardRules: %+v, %v", rules, err)
	}
	toggled, err := w.ToggleBoardRule("local", "r1", false)
	if err != nil || toggled.Enabled {
		t.Fatalf("ToggleBoardRule: %+v, %v", toggled, err)
	}
	if err := w.DeleteBoardRule("local", "r1"); err != nil {
		t.Fatalf("DeleteBoardRule: %v", err)
	}

	// Forge accounts CRUD + agent account assignment.
	acc, err := w.AddAccount(accounts.AddInput{
		Name:     "Dev Gitea",
		Platform: accounts.PlatformGitea,
		BaseURL:  forgeURL,
		Token:    "good-token",
	})
	if err != nil || acc.Username != "coder-bot" {
		t.Fatalf("AddAccount: %+v, %v", acc, err)
	}
	renamed, err := w.RenameAccount(acc.ID, "Prod Gitea")
	if err != nil || renamed.Name != "Prod Gitea" {
		t.Fatalf("RenameAccount: %+v, %v", renamed, err)
	}
	accs, err := w.Accounts()
	if err != nil || len(accs) != 1 || accs[0].Name != "Prod Gitea" {
		t.Fatalf("Accounts: %+v, %v", accs, err)
	}
	if err := w.RemoveAccount(acc.ID); err != nil {
		t.Fatalf("RemoveAccount: %v", err)
	}

	// DeleteBoard.
	if err := w.DeleteBoard("local"); err != nil {
		t.Fatalf("DeleteBoard: %v", err)
	}
	if _, err := w.Board("local"); err == nil {
		t.Fatal("expected error for deleted board")
	}
}

func TestBoardAPIResolutionAndErrors(t *testing.T) {
	// Nil boards func and nil returned boardAPI -> errNoBoards across all methods.
	for _, p := range []*profile{
		{},
		{boards: func() boardAPI { return nil }},
	} {
		w := newWindow(p, "Luna")
		if _, err := w.Boards(); !errors.Is(err, errNoBoards) {
			t.Fatalf("Boards: %v", err)
		}
		if _, err := w.Board("x"); !errors.Is(err, errNoBoards) {
			t.Fatalf("Board: %v", err)
		}
		if _, err := w.Ticket("x", "1"); !errors.Is(err, errNoBoards) {
			t.Fatalf("Ticket: %v", err)
		}
		if _, err := w.SaveBoard(store.BoardConfig{}); !errors.Is(err, errNoBoards) {
			t.Fatalf("SaveBoard: %v", err)
		}
		if err := w.DeleteBoard("x"); !errors.Is(err, errNoBoards) {
			t.Fatalf("DeleteBoard: %v", err)
		}
		if _, err := w.SyncBoard("x"); !errors.Is(err, errNoBoards) {
			t.Fatalf("SyncBoard: %v", err)
		}
		if _, err := w.BoardRules("x"); !errors.Is(err, errNoBoards) {
			t.Fatalf("BoardRules: %v", err)
		}
		if _, err := w.SaveBoardRule("x", store.TriggerRule{}); !errors.Is(err, errNoBoards) {
			t.Fatalf("SaveBoardRule: %v", err)
		}
		if _, err := w.ToggleBoardRule("x", "r", true); !errors.Is(err, errNoBoards) {
			t.Fatalf("ToggleBoardRule: %v", err)
		}
		if err := w.DeleteBoardRule("x", "r"); !errors.Is(err, errNoBoards) {
			t.Fatalf("DeleteBoardRule: %v", err)
		}
		if _, err := w.Accounts(); !errors.Is(err, errNoBoards) {
			t.Fatalf("Accounts: %v", err)
		}
		if _, err := w.AddAccount(accounts.AddInput{}); !errors.Is(err, errNoBoards) {
			t.Fatalf("AddAccount: %v", err)
		}
		if _, err := w.RenameAccount("a", "b"); !errors.Is(err, errNoBoards) {
			t.Fatalf("RenameAccount: %v", err)
		}
		if err := w.RemoveAccount("a"); !errors.Is(err, errNoBoards) {
			t.Fatalf("RemoveAccount: %v", err)
		}
		w.Close()
	}

	// Error branches in boardList, boardView(empty), boardRules, accountList, nil lanes/items normalization, and nil parent ctx.
	stub := &stubBoardAPI{
		boards: []store.BoardConfig{{ID: "b1", Name: "B1", Source: store.SourceLocal}},
		views:  map[string]store.BoardView{"b1": {Config: store.BoardConfig{ID: "b1"}}},
	}
	p := &profile{boards: func() boardAPI { return stub }}
	view, err := p.boardView(context.Background(), "b1")
	if err != nil || view.Lanes == nil || view.Items == nil {
		t.Fatalf("expected non-nil Lanes and Items: %+v, %v", view, err)
	}
	stub.listErr = errors.New("list failed")
	if _, err := p.boardList(context.Background()); err == nil {
		t.Fatal("expected boardList error")
	}
	if _, err := p.boardView(context.Background(), ""); err == nil {
		t.Fatal("expected boardView('') error when ListBoards fails")
	}
	if _, err := (&profile{boards: func() boardAPI {
		return serviceBoardAPI{svc: func() *store.Service { s, _ := newTestBoardService(t, home.Dir(t.TempDir())); return s }()}
	}}).boardRules(context.Background(), "missing"); err == nil {
		t.Fatal("expected boardRules error on missing board")
	}
	// Accounts store nil error branch.
	reg := store.NewRegistry()
	noAccSvc, err := store.NewService(store.ServiceOptions{DataDir: t.TempDir(), Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&profile{boards: func() boardAPI { return serviceBoardAPI{svc: noAccSvc} }}).accountList(context.Background()); err == nil {
		t.Fatal("expected accountList error when accounts store is nil")
	}

	// resolveBoardAPI: empty dir -> nil; in-process *store.Service -> serviceBoardAPI;
	// root dir -> HTTP client; secondary profile dir -> HTTP client with Ouro-Profile header.
	if api := resolveBoardAPI(nil, ""); api != nil {
		t.Fatalf("expected nil api for empty dir, got %T", api)
	}
	rootDir := home.Dir(t.TempDir())
	svc, _ := newTestBoardService(t, rootDir)
	k := kernel.New()
	var ctx *plugin.Context
	if err := k.Start(plugin.New("board-test", func(c *plugin.Context, _ struct{}) error {
		ctx = c
		plugin.Add(c, svc)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	if api := resolveBoardAPI(ctx, rootDir); api == nil {
		t.Fatal("expected in-process serviceBoardAPI")
	}

	// Standalone desktop GUI fallback over Unix socket (with secondary profile ID).
	sockRoot := home.Dir(t.TempDir())
	profDir := home.Dir(filepath.Join(string(sockRoot), "profiles", "0123456789ab"))
	if err := os.MkdirAll(string(profDir), 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := profDir.Socket()
	_ = os.MkdirAll(filepath.Dir(sockPath), 0o700)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotProfile string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProfile = r.Header.Get("Ouro-Profile")
		svc.Handler().ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = os.Remove(sockPath) })

	sockAPI := resolveBoardAPI(nil, profDir)
	if _, err := sockAPI.ListBoards(context.Background()); err != nil {
		t.Fatalf("ListBoards over unix socket: %v", err)
	}
	if gotProfile != "0123456789ab" {
		t.Fatalf("Ouro-Profile header = %q, want 0123456789ab", gotProfile)
	}
}

func TestThePageServesBoardsRulesAndAccounts(t *testing.T) {
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{Enabled: true, User: "owner", Password: hash}}); err != nil {
		t.Fatal(err)
	}
	svc, forgeURL := newTestBoardService(t, dir)
	p := fakeProfile("pythia")
	p.dir = dir
	p.boards = func() boardAPI { return serviceBoardAPI{svc: svc} }
	server := httptest.NewServer(newWebFront(dir, p).handler)
	t.Cleanup(server.Close)
	client := stillClient()

	// Unauthenticated requests are rejected.
	for _, path := range []string{"/api/boards", "/api/board", "/api/ticket?board=local&id=1", "/api/board/rules?board=local", "/api/accounts"} {
		res := do(t, client, http.MethodGet, server.URL+path, nil, nil)
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without login: %d", path, res.StatusCode)
		}
		res.Body.Close()
	}

	login := signIn(t, client, server.URL, "owner", "correct horse battery")
	cookie := sessionOf(t, login)
	login.Body.Close()

	post := func(path, raw string, sameOrigin bool) *http.Response {
		req, err := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(cookie)
		req.Header.Set("Content-Type", "application/json")
		if sameOrigin {
			req.Header.Set(webHeader, "1")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Missing X-Ouro-Web header -> 403; invalid JSON -> 400.
	res := post("/api/board/save", `{}`, false)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("save without same-origin: %d", res.StatusCode)
	}
	res.Body.Close()
	for _, path := range []string{
		"/api/board/save", "/api/board/delete", "/api/board/sync",
		"/api/board/rule/save", "/api/board/rule/toggle", "/api/board/rule/delete",
		"/api/account/add", "/api/account/rename", "/api/account/remove",
	} {
		res := post(path, `{bad`, true)
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s invalid JSON: %d", path, res.StatusCode)
		}
		res.Body.Close()
	}

	// Missing board or id query param on /api/ticket -> 400.
	res = do(t, client, http.MethodGet, server.URL+"/api/ticket?board=local", cookie, nil)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("/api/ticket missing id: %d", res.StatusCode)
	}
	res.Body.Close()

	// Save board, sync, create item, fetch /api/boards, /api/board, /api/ticket.
	res = post("/api/board/save", `{"id":"local","name":"Local","source":"local","listen_mentions":true}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/board/save: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()

	res = post("/api/board/sync", `{"id":"local"}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/board/sync: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()

	it, err := svc.CreateItem(context.Background(), "local", "thread", store.CreateInput{Title: "Web ticket", Body: "details", LaneID: store.New})
	if err != nil {
		t.Fatal(err)
	}
	res = do(t, client, http.MethodGet, server.URL+"/api/boards", cookie, nil)
	var summaries []BoardSummary
	if err := json.Unmarshal([]byte(body(t, res)), &summaries); err != nil || len(summaries) != 1 {
		t.Fatalf("/api/boards: %+v, %v", summaries, err)
	}
	res = do(t, client, http.MethodGet, server.URL+"/api/board?id=local", cookie, nil)
	var bv store.BoardView
	if err := json.Unmarshal([]byte(body(t, res)), &bv); err != nil || bv.Config.ID != "local" || len(bv.Items) != 1 {
		t.Fatalf("/api/board: %+v, %v", bv, err)
	}
	res = do(t, client, http.MethodGet, server.URL+"/api/ticket?board=local&id="+it.ID, cookie, nil)
	var gotIt store.Item
	if err := json.Unmarshal([]byte(body(t, res)), &gotIt); err != nil || gotIt.Title != "Web ticket" {
		t.Fatalf("/api/ticket: %+v, %v", gotIt, err)
	}

	// Rules endpoints.
	res = post("/api/board/rule/save", `{"board":"local","rule":{"id":"r1","name":"R1","enabled":true,"event":"lane_enter","lane_id":"new","agent_id":"thread","prompt":"Go"}}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/board/rule/save: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()
	res = do(t, client, http.MethodGet, server.URL+"/api/board/rules?board=local", cookie, nil)
	var rules []store.TriggerRule
	if err := json.Unmarshal([]byte(body(t, res)), &rules); err != nil || len(rules) != 1 {
		t.Fatalf("/api/board/rules: %+v, %v", rules, err)
	}
	res = post("/api/board/rule/toggle", `{"board":"local","rule":"r1","enabled":false}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/board/rule/toggle: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()
	res = post("/api/board/rule/delete", `{"board":"local","rule":"r1"}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/board/rule/delete: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()

	// Accounts endpoints.
	res = post("/api/account/add", `{"name":"Gitea","platform":"gitea","base_url":"`+forgeURL+`","token":"good-token"}`, true)
	var acc accounts.Account
	if err := json.Unmarshal([]byte(body(t, res)), &acc); err != nil || acc.ID == "" {
		t.Fatalf("/api/account/add: %+v, %v", acc, err)
	}
	res = do(t, client, http.MethodGet, server.URL+"/api/accounts", cookie, nil)
	var accList []accounts.Account
	if err := json.Unmarshal([]byte(body(t, res)), &accList); err != nil || len(accList) != 1 {
		t.Fatalf("/api/accounts: %+v, %v", accList, err)
	}
	res = post("/api/account/rename", `{"id":"`+acc.ID+`","name":"Gitea 2"}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/account/rename: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()
	res = post("/api/account/remove", `{"id":"`+acc.ID+`"}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/account/remove: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()

	// Delete board.
	res = post("/api/board/delete", `{"id":"local"}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/board/delete: %d %s", res.StatusCode, body(t, res))
	}
	res.Body.Close()
}

func TestWindowAgentAccountsBinding(t *testing.T) {
	p, _ := renamable("pythia")
	p.dir = home.Dir(t.TempDir())
	w := newWindow(p, "pythia")
	t.Cleanup(w.Close)

	accs := []string{"acc-1", "acc-2"}
	made, err := w.CreateAgent(AgentChange{Name: "Coder", Accounts: &accs})
	if err != nil || !slices.Equal(made.Accounts, []string{"acc-1", "acc-2"}) {
		t.Fatalf("CreateAgent with accounts: %+v, %v", made, err)
	}
	// Update without Accounts (nil) preserves existing accounts.
	updated, err := w.UpdateAgent(made.ID, AgentChange{Name: "Coder", Soul: "Fast."})
	if err != nil || !slices.Equal(updated.Accounts, []string{"acc-1", "acc-2"}) {
		t.Fatalf("UpdateAgent nil accounts: %+v, %v", updated, err)
	}
	// Update with explicit Accounts replaces them.
	next := []string{"acc-3"}
	updated, err = w.UpdateAgent(made.ID, AgentChange{Name: "Coder", Soul: "Fast.", Accounts: &next})
	if err != nil || !slices.Equal(updated.Accounts, []string{"acc-3"}) {
		t.Fatalf("UpdateAgent explicit accounts: %+v, %v", updated, err)
	}
	// Archivist rejects accounts.
	if _, err := w.UpdateAgent("archivist", AgentChange{Name: "Archivist", Accounts: &next}); err == nil {
		t.Fatal("expected archivist accounts to be rejected")
	}
}
