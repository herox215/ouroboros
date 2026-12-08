package board_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/agents"
	"ouroboros/internal/board"
	"ouroboros/internal/credentials"
	"ouroboros/internal/gitauth"
	"ouroboros/internal/worktree"
)

type noopBackend struct{}

func (noopBackend) Sync(context.Context, board.SyncCursor) (board.SyncResult, error) {
	return board.SyncResult{}, nil
}
func (noopBackend) Create(context.Context, board.Actor, board.CreateInput) (board.Item, error) {
	return board.Item{}, nil
}
func (noopBackend) Edit(context.Context, board.Actor, string, board.EditPatch) (board.Item, error) {
	return board.Item{}, nil
}
func (noopBackend) Move(context.Context, board.Actor, string, string) (board.Item, error) {
	return board.Item{}, nil
}
func (noopBackend) Comment(context.Context, board.Actor, string, string) (board.ItemComment, error) {
	return board.ItemComment{}, nil
}

func TestServiceReadAndActorGitAuth(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "token tok-reader":
			_, _ = w.Write([]byte(`{"id":1,"login":"reader","full_name":"Reader"}`))
		case "token tok-bot":
			_, _ = w.Write([]byte(`{"id":2,"login":"ouro-bot","full_name":"Ouro Bot"}`))
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}
	}))
	defer forge.Close()

	otherForge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":9,"login":"other","full_name":"Other"}`))
	}))
	defer otherForge.Close()

	creds := credentials.Open(dir)
	accStore := accounts.NewStoreWithClient(creds, forge.Client())
	readAcc, err := accStore.Add(ctx, accounts.AddInput{Name: "Reader", Platform: accounts.PlatformGitea, BaseURL: forge.URL, Token: "tok-reader"})
	if err != nil {
		t.Fatal(err)
	}
	botAcc, err := accStore.Add(ctx, accounts.AddInput{Name: "Ouro Bot", Platform: accounts.PlatformGitea, BaseURL: forge.URL, Token: "tok-bot"})
	if err != nil {
		t.Fatal(err)
	}
	otherAcc, err := accStore.Add(ctx, accounts.AddInput{Name: "Other", Platform: accounts.PlatformGitea, BaseURL: otherForge.URL, Token: "tok-other"})
	if err != nil {
		t.Fatal(err)
	}

	agStore := agents.Open(filepath.Join(dir, "agents.json"))
	bot, err := agStore.Create(agents.Agent{Name: "Coder", Description: "codes"})
	if err != nil {
		t.Fatal(err)
	}
	if err := agStore.Update(bot.ID, agents.Change{Accounts: &[]string{botAcc.ID}}); err != nil {
		t.Fatal(err)
	}

	reg := board.NewRegistry()
	_ = reg.Register(board.SourceLocal, func(board.BoardConfig) (board.Backend, error) { return noopBackend{}, nil })
	_ = reg.Register(board.SourceGitea, func(board.BoardConfig) (board.Backend, error) { return noopBackend{}, nil })

	svc, err := board.NewService(board.ServiceOptions{
		DataDir:  dir,
		Registry: reg,
		Accounts: accStore,
		Agents:   agStore,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Local board returns (nil, nil) for ReadGitAuth and ActorGitAuth.
	if _, err := svc.SaveBoard(board.BoardConfig{ID: "loc", Name: "Local", Source: board.SourceLocal}); err != nil {
		t.Fatal(err)
	}
	if c, err := svc.ReadGitAuth("loc"); err != nil || c != nil {
		t.Fatalf("local ReadGitAuth = %v, %v", c, err)
	}
	if c, err := svc.ActorGitAuth("loc", bot.ID); err != nil || c != nil {
		t.Fatalf("local ActorGitAuth = %v, %v", c, err)
	}
	if _, err := svc.ActorGitAuth("loc", "unknown-agent"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for unknown agent, got %v", err)
	}
	if _, err := svc.ReadGitAuth("missing"); !errors.Is(err, board.ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}
	if _, err := svc.ActorGitAuth("missing", bot.ID); !errors.Is(err, board.ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound, got %v", err)
	}

	// Remote Gitea board returns separate read_account and actor credentials.
	if _, err := svc.SaveBoard(board.BoardConfig{
		ID:          "gt",
		Name:        "Gitea",
		Source:      board.SourceGitea,
		BaseURL:     forge.URL,
		Repo:        "owner/repo",
		ReadAccount: readAcc.ID,
	}); err != nil {
		t.Fatal(err)
	}
	rAuth, err := svc.ReadGitAuth("gt")
	if err != nil || rAuth.AccountID != readAcc.ID || rAuth.Token != "tok-reader" {
		t.Fatalf("ReadGitAuth = %#v, %v", rAuth, err)
	}
	aAuth, err := svc.ActorGitAuth("gt", bot.ID)
	if err != nil || aAuth.AccountID != botAcc.ID || aAuth.Token != "tok-bot" {
		t.Fatalf("ActorGitAuth = %#v, %v", aAuth, err)
	}
	// Agent without matching account or unknown agent on remote board fails closed.
	if _, err := svc.ActorGitAuth("gt", agents.Thread); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for unassigned thread agent, got %v", err)
	}
	if _, err := svc.ActorGitAuth("gt", "unknown-agent"); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for unknown agent on remote board, got %v", err)
	}

	// Failure paths in ReadGitAuth when boards.json has stale/missing/corrupt entries.
	cfgStore := board.NewConfigStore(dir)
	saveRaw := func(cfg board.BoardConfig) {
		t.Helper()
		if err := cfgStore.Upsert(cfg); err != nil {
			t.Fatal(err)
		}
	}
	// Empty read_account.
	saveRaw(board.BoardConfig{ID: "gt-noread", Name: "NoRead", Source: board.SourceGitea, BaseURL: forge.URL, Repo: "a/b"})
	if _, err := svc.ReadGitAuth("gt-noread"); !errors.Is(err, gitauth.ErrMissingAccount) {
		t.Fatalf("expected ErrMissingAccount for empty read_account, got %v", err)
	}
	// Unknown read_account.
	saveRaw(board.BoardConfig{ID: "gt-unknown", Name: "Unknown", Source: board.SourceGitea, BaseURL: forge.URL, Repo: "a/b", ReadAccount: "nope"})
	if _, err := svc.ReadGitAuth("gt-unknown"); !errors.Is(err, gitauth.ErrMissingAccount) {
		t.Fatalf("expected ErrMissingAccount for unknown read_account, got %v", err)
	}
	// Invalid base_url in persisted boards.json.
	saveRaw(board.BoardConfig{ID: "gt-badurl", Name: "BadURL", Source: board.SourceGitea, BaseURL: "ftp://bad", Repo: "a/b", ReadAccount: readAcc.ID})
	if _, err := svc.ReadGitAuth("gt-badurl"); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid base_url, got %v", err)
	}
	// Mismatched read_account base URL.
	saveRaw(board.BoardConfig{ID: "gt-mismatch", Name: "Mismatch", Source: board.SourceGitea, BaseURL: forge.URL, Repo: "a/b", ReadAccount: otherAcc.ID})
	if _, err := svc.ReadGitAuth("gt-mismatch"); !errors.Is(err, gitauth.ErrMissingAccount) {
		t.Fatalf("expected ErrMissingAccount for mismatched read_account, got %v", err)
	}
	// Corrupt token secret on disk for read_account.
	credFile := filepath.Join(dir, "credentials.json")
	rawJSON, err := os.ReadFile(credFile)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := strings.Replace(string(rawJSON), `"tok-reader"`, `""`, 1)
	if err := os.WriteFile(credFile, []byte(corrupted), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReadGitAuth("gt"); !errors.Is(err, gitauth.ErrMissingAccount) {
		t.Fatalf("expected ErrMissingAccount for empty token, got %v", err)
	}

	// Service with nil accounts store fails closed.
	noAccSvc, err := board.NewService(board.ServiceOptions{DataDir: dir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noAccSvc.ReadGitAuth("gt"); !errors.Is(err, gitauth.ErrMissingAccount) {
		t.Fatalf("expected ErrMissingAccount with nil accounts store, got %v", err)
	}
	if _, err := noAccSvc.ActorGitAuth("gt", agents.Thread); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized with nil accounts store, got %v", err)
	}
}

func TestServiceCleanupWorktreeOrphanAndStaleRecord(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)

	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "--initial-branch=main")
	_ = os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("hi\n"), 0o644)
	git("add", ".")
	git("commit", "-m", "init")

	wtMgr := worktree.New(filepath.Join(dir, "wt"))
	reg := board.NewRegistry()
	_ = reg.Register(board.SourceLocal, func(board.BoardConfig) (board.Backend, error) { return noopBackend{}, nil })
	svc, err := board.NewService(board.ServiceOptions{
		DataDir:   dir,
		Registry:  reg,
		Worktrees: wtMgr,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SaveBoard(board.BoardConfig{ID: "b1", Name: "B1", Source: board.SourceLocal}); err != nil {
		t.Fatal(err)
	}

	// 1. Orphaned dirty worktree on disk (not yet recorded in RuntimeStore) gets recorded as protected!
	lease, err := wtMgr.Acquire(ctx, worktree.AcquireRequest{BoardID: "b1", RepoDir: repoDir, TicketKey: "ghost-1"})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(lease.Path, "dirty.txt"), []byte("wip"), 0o644)
	res, err := svc.CleanupWorktree(ctx, "b1", "ghost-1", false)
	if err != nil || !res.Protected || res.Removed {
		t.Fatalf("expected protected orphan, got %+v, err=%v", res, err)
	}
	rt, err := svc.Runtime("b1")
	if err != nil {
		t.Fatal(err)
	}
	ws, ok := rt.Worktree("ghost-1")
	if !ok || !ws.Protected || !strings.Contains(ws.ProtectionReason, "uncommitted") {
		t.Fatalf("expected orphan worktree recorded as protected, got %+v (ok=%v)", ws, ok)
	}

	// 2. Stale RuntimeStore record whose worktree dir is already gone on disk gets pruned from RuntimeStore!
	_ = rt.PutWorktree(board.WorktreeState{ItemID: "gone-1", Path: filepath.Join(dir, "wt", "b1", "worktrees", "gone-1"), Branch: "ouro/ticket-gone-1", RepoDir: repoDir})
	res, err = svc.CleanupWorktree(ctx, "b1", "gone-1", false)
	if err != nil || res.Removed || res.Protected {
		t.Fatalf("expected missing worktree cleanup no-op, got %+v, err=%v", res, err)
	}
	if _, ok := rt.Worktree("gone-1"); ok {
		t.Fatal("expected stale runtime worktree record to be removed")
	}
}
