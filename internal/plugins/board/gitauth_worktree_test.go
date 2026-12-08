package board

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/agents"
	store "ouroboros/internal/board"
	"ouroboros/internal/credentials"
	"ouroboros/internal/gitauth"
	"ouroboros/internal/guard"
	"ouroboros/internal/plugins/shell"
	"ouroboros/internal/session"
	"ouroboros/internal/workdir"
	"ouroboros/internal/worktree"
)

// TestBoardGitAuthMockForgesEndToEnd exercises private repo clone/fetch as
// read_account, isolated worktree execution, git push via the real bash tool as
// the acting agent's AuthorizeActor account, zero token leakage anywhere on
// disk/logs/errors, and automatic worktree + local branch cleanup after work
// completes — across Gitea, GitHub, and GitLab mock forges.
func TestBoardGitAuthMockForgesEndToEnd(t *testing.T) {
	execPathOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	httpBackend := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")

	type forgeSpec struct {
		source     store.Source
		platform   string
		readUser   string
		readToken  string
		botUser    string
		botToken   string
		wantReadU  string
		wantWriteU string
		userJSON   func(user string) string
		verifyAuth func(r *http.Request) string
	}
	specs := []forgeSpec{
		{
			source: store.SourceGitea, platform: accounts.PlatformGitea,
			readUser: "reader-gt", readToken: "gt_read_tok_secret",
			botUser: "ouro-bot", botToken: "gt_bot_tok_secret",
			wantReadU: "reader-gt", wantWriteU: "ouro-bot",
			userJSON:   func(u string) string { return `{"id":10,"login":"` + u + `","full_name":"` + u + `"}` },
			verifyAuth: func(r *http.Request) string { return strings.TrimPrefix(r.Header.Get("Authorization"), "token ") },
		},
		{
			source: store.SourceGitHub, platform: accounts.PlatformGitHub,
			readUser: "reader-gh", readToken: "ghp_read_tok_secret",
			botUser: "ouro-gh", botToken: "ghp_bot_tok_secret",
			wantReadU: "x-access-token", wantWriteU: "x-access-token",
			userJSON:   func(u string) string { return `{"id":20,"login":"` + u + `","name":"` + u + `"}` },
			verifyAuth: func(r *http.Request) string { return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") },
		},
		{
			source: store.SourceGitLab, platform: accounts.PlatformGitLab,
			readUser: "reader-gl", readToken: "glpat_read_tok_secret",
			botUser: "ouro-gl", botToken: "glpat_bot_tok_secret",
			wantReadU: "oauth2", wantWriteU: "oauth2",
			userJSON:   func(u string) string { return `{"id":30,"username":"` + u + `","name":"` + u + `"}` },
			verifyAuth: func(r *http.Request) string { return r.Header.Get("PRIVATE-TOKEN") },
		},
	}

	for _, sp := range specs {
		t.Run(string(sp.source), func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			gitRoot := filepath.Join(tmp, "git-server")
			bareRepo := filepath.Join(gitRoot, "herox215", "ouroboros.git")
			if err := os.MkdirAll(filepath.Dir(bareRepo), 0o755); err != nil {
				t.Fatal(err)
			}
			runGit := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				if dir != "" {
					cmd.Dir = dir
				}
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=Seed", "GIT_AUTHOR_EMAIL=seed@example.com",
					"GIT_COMMITTER_NAME=Seed", "GIT_COMMITTER_EMAIL=seed@example.com",
				)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			runGit("", "init", "--bare", "--initial-branch=main", bareRepo)
			seed := filepath.Join(tmp, "seed")
			runGit("", "clone", bareRepo, seed)
			_ = os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644)
			runGit(seed, "add", ".")
			runGit(seed, "commit", "-m", "initial")
			runGit(seed, "push", "-u", "origin", "main")
			runGit(bareRepo, "symbolic-ref", "HEAD", "refs/heads/main")
			runGit(bareRepo, "config", "http.receivepack", "true")

			var mu sync.Mutex
			var readUsers, writeUsers []string
			rejectReads := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Account verification API endpoints.
				if strings.HasSuffix(r.URL.Path, "/user") {
					tok := sp.verifyAuth(r)
					w.Header().Set("Content-Type", "application/json")
					switch tok {
					case sp.readToken:
						_, _ = w.Write([]byte(sp.userJSON(sp.readUser)))
					case sp.botToken:
						_, _ = w.Write([]byte(sp.userJSON(sp.botUser)))
					default:
						http.Error(w, "unauthorized", http.StatusUnauthorized)
					}
					return
				}
				// Smart HTTP Git endpoints.
				user, pass, ok := r.BasicAuth()
				if !ok {
					w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				isPush := strings.Contains(r.URL.RawQuery, "git-receive-pack") || strings.HasSuffix(r.URL.Path, "/git-receive-pack")
				mu.Lock()
				rej := rejectReads
				if isPush {
					writeUsers = append(writeUsers, user)
				} else {
					readUsers = append(readUsers, user)
				}
				mu.Unlock()
				if isPush {
					if user != sp.wantWriteU || pass != sp.botToken {
						http.Error(w, "forbidden", http.StatusForbidden)
						return
					}
				} else {
					if rej || ((user != sp.wantReadU || pass != sp.readToken) && (user != sp.wantWriteU || pass != sp.botToken)) {
						w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
				}
				(&cgi.Handler{
					Path: httpBackend,
					Env:  []string{"GIT_PROJECT_ROOT=" + gitRoot, "GIT_HTTP_EXPORT_ALL=1"},
				}).ServeHTTP(w, r)
			}))
			defer srv.Close()

			dataDir := filepath.Join(tmp, "data")
			workspacesDir := filepath.Join(tmp, "workspaces")
			if err := os.MkdirAll(dataDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(workspacesDir, 0o755); err != nil {
				t.Fatal(err)
			}
			wtMgr := worktree.New(filepath.Join(workspacesDir, ".ouro-boards"))

			credsStore := credentials.Open(dataDir)
			accStore := accounts.NewStoreWithClient(credsStore, srv.Client())
			readAcc, err := accStore.Add(ctx, accounts.AddInput{Name: "Reader", Platform: sp.platform, BaseURL: srv.URL, Token: sp.readToken})
			if err != nil {
				t.Fatalf("add read account: %v", err)
			}
			botAcc, err := accStore.Add(ctx, accounts.AddInput{Name: "Bot", Platform: sp.platform, BaseURL: srv.URL, Token: sp.botToken})
			if err != nil {
				t.Fatalf("add bot account: %v", err)
			}

			agStore := agents.Open(filepath.Join(dataDir, "agents.json"))
			coder, err := agStore.Create(agents.Agent{Name: "Coder", Description: "codes"})
			if err != nil {
				t.Fatal(err)
			}
			if err := agStore.Update(coder.ID, agents.Change{Accounts: &[]string{botAcc.ID}}); err != nil {
				t.Fatal(err)
			}

			stub := &stubReviewBackend{
				lanes: store.DefaultLocalLanes(),
				items: []store.Item{{ID: "15", Key: "#15", Title: "Fix README", LaneID: store.Progress}},
			}
			reg := store.NewRegistry()
			_ = reg.Register(sp.source, func(store.BoardConfig) (store.Backend, error) { return stub, nil })

			now := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
			svc, err := store.NewService(store.ServiceOptions{
				DataDir:   dataDir,
				Registry:  reg,
				Accounts:  accStore,
				Agents:    agStore,
				Worktrees: wtMgr,
				Now:       func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := svc.SaveBoard(store.BoardConfig{
				ID:             "forge-board",
				Name:           "Forge Board",
				Source:         sp.source,
				BaseURL:        srv.URL,
				Repo:           "herox215/ouroboros",
				ReadAccount:    readAcc.ID,
				ListenMentions: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = svc.SyncBoard(ctx, cfg.ID)

			fs := &fakeSessions{}
			var logged []string
			eng := newEngine(svc, fs, nil, func(f string, a ...any) { logged = append(logged, f) })
			eng.now = func() time.Time { return now }

			// 1. Rejected read token fails closed with clear message and zero token leak.
			mu.Lock()
			rejectReads = true
			mu.Unlock()
			_, _, err = eng.runOrContinueSession(ctx, cfg, stub.items[0], coder.ID, "implement")
			if err == nil {
				t.Fatal("expected fail-closed clone error on rejected token")
			}
			if strings.Contains(err.Error(), sp.readToken) || strings.Contains(err.Error(), sp.botToken) {
				t.Fatalf("token leaked in error: %v", err)
			}
			if !strings.Contains(err.Error(), readAcc.ID) || !strings.Contains(err.Error(), srv.URL) || !strings.Contains(err.Error(), "HTTP 401") {
				t.Fatalf("error missing account/baseURL/HTTP status: %v", err)
			}
			mu.Lock()
			rejectReads = false
			mu.Unlock()

			// 2. board_run clones as read_account, acquires worktree, and passes actor GitAuth to RunWork!
			tools := eng.threadTools()
			out, err := callTool(t, findTool(t, tools, ToolBoardRun), boardRunArgs{
				Board:  cfg.ID,
				Ticket: "15",
				Agent:  coder.ID,
				Prompt: "fix readme and push",
			})
			if err != nil {
				t.Fatalf("board_run: %v", err)
			}
			if !strings.Contains(out, "Started session") || len(fs.works) != 1 {
				t.Fatalf("unexpected board_run output=%q works=%d", out, len(fs.works))
			}
			w := fs.works[0]
			if w.GitAuth == nil || w.GitAuth.AccountID != botAcc.ID {
				t.Fatalf("expected actor GitAuth for bot account, got %#v", w.GitAuth)
			}
			baseRepo := filepath.Join(workspacesDir, ".ouro-boards", "forge-board", "repo")
			if !wtMgr.IsProtectedBase(baseRepo) || w.Directory == baseRepo {
				t.Fatalf("expected isolated worktree (dir=%q, base=%q)", w.Directory, baseRepo)
			}

			// 3. Execute real bash tool inside the worktree with w.GitAuth to commit and push!
			g := &guard.Guard{
				Home:           dataDir,
				Workspace:      workspacesDir,
				Protected:      func() ([]string, error) { return nil, nil },
				ProtectedBases: wtMgr.ProtectedBases,
			}
			bashTool := shell.Tool(g)
			bashCtx := workdir.With(gitauth.With(ctx, w.GitAuth), w.Directory)
			pushCmd, _ := json.Marshal(map[string]any{
				"command": `echo "updated" >> README.md && git -c user.name=Bot -c user.email=bot@example.com add README.md && git -c user.name=Bot -c user.email=bot@example.com commit -m "fix" && git push -u origin HEAD`,
			})
			bashOut, err := bashTool.Run(bashCtx, pushCmd)
			if err != nil || !strings.HasPrefix(bashOut, "exit 0") {
				t.Fatalf("bash git push failed: err=%v out=%s", err, bashOut)
			}
			if strings.Contains(bashOut, sp.botToken) || strings.Contains(bashOut, sp.readToken) {
				t.Fatalf("token leaked into bash output: %s", bashOut)
			}

			// Verify base checkout remained completely unchanged.
			baseReadme, err := os.ReadFile(filepath.Join(baseRepo, "README.md"))
			if err != nil || string(baseReadme) != "hello\n" {
				t.Fatalf("base checkout was modified: %q, err=%v", string(baseReadme), err)
			}

			// Verify tokens NEVER appear in .git/config or any file under workspacesDir!
			err = filepath.WalkDir(workspacesDir, func(path string, d os.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for _, tok := range []string{sp.readToken, sp.botToken} {
					if strings.Contains(string(b), tok) {
						t.Errorf("token %q persisted in %s", tok, path)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			// Verify HTTP server saw read_account for clone and actor account for push!
			mu.Lock()
			gotRead := append([]string(nil), readUsers...)
			gotWrite := append([]string(nil), writeUsers...)
			mu.Unlock()
			if len(gotRead) == 0 || gotRead[len(gotRead)-1] != sp.wantReadU {
				t.Fatalf("expected clone/fetch user %q, got %v", sp.wantReadU, gotRead)
			}
			if len(gotWrite) == 0 || gotWrite[len(gotWrite)-1] != sp.wantWriteU {
				t.Fatalf("expected push user %q, got %v", sp.wantWriteU, gotWrite)
			}

			// 4. Finish the pushed session -> worktree AND local branch are automatically removed!
			fs.resultChans[0] <- session.ScheduledResult{Text: "Pushed fix"}
			eng.wg.Wait()

			if wts, _ := wtMgr.List(cfg.ID); len(wts) != 0 {
				t.Fatalf("expected worktree removed after pushed session ended, still have %+v", wts)
			}
			branchCheck := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/ouro/ticket-15")
			branchCheck.Dir = baseRepo
			if branchCheck.Run() == nil {
				t.Fatal("expected local branch ouro/ticket-15 to be deleted after cleanup")
			}
			// Remote bare repo received the pushed branch!
			remoteCheck := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/ouro/ticket-15")
			remoteCheck.Dir = bareRepo
			if remoteCheck.Run() != nil {
				t.Fatal("expected pushed branch ouro/ticket-15 on remote")
			}
			rt, _ := svc.Runtime(cfg.ID)
			sess, ok := rt.Session("15", coder.ID)
			if !ok || sess.WorktreeNote != "worktree cleaned up" || sess.WorktreePath != "" {
				t.Fatalf("expected cleaned up session metadata, got %+v", sess)
			}
		})
	}
}

func TestBoardWorktreeNotesProtectedOrphansAndAbortedSessions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)

	repoDir := initGitRepo(t, filepath.Join(dir, "repo"))
	plainDir := filepath.Join(dir, "plain-notes")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wtMgr := worktree.New(filepath.Join(dir, "wt"))

	stub := &stubReviewBackend{
		lanes: store.DefaultLocalLanes(),
		items: []store.Item{
			{ID: "1", Key: "b#1", Title: "Dirty Work", LaneID: store.Progress},
			{ID: "2", Key: "b#2", Title: "Will Delete Clean", LaneID: store.Progress},
			{ID: "3", Key: "b#3", Title: "Will Delete Dirty", LaneID: store.Progress},
		},
	}
	reg := store.NewRegistry()
	_ = reg.Register(store.SourceLocal, func(store.BoardConfig) (store.Backend, error) { return stub, nil })
	_ = reg.Register(store.SourceGitea, func(store.BoardConfig) (store.Backend, error) { return stub, nil })

	svc, err := store.NewService(store.ServiceOptions{
		DataDir:   dir,
		Registry:  reg,
		Worktrees: wtMgr,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgGit, err := svc.SaveBoard(store.BoardConfig{ID: "gitb", Name: "Git Board", Source: store.SourceLocal, Workspace: repoDir})
	if err != nil {
		t.Fatal(err)
	}
	cfgNoWS, err := svc.SaveBoard(store.BoardConfig{ID: "nowsb", Name: "No WS", Source: store.SourceLocal})
	if err != nil {
		t.Fatal(err)
	}
	cfgPlain, err := svc.SaveBoard(store.BoardConfig{ID: "plainb", Name: "Plain Dir", Source: store.SourceLocal, Workspace: plainDir})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = svc.SyncBoard(ctx, cfgGit.ID)
	_, _ = svc.SyncBoard(ctx, cfgNoWS.ID)
	_, _ = svc.SyncBoard(ctx, cfgPlain.ID)

	fs := &fakeSessions{}
	var logs []string
	eng := newEngine(svc, fs, nil, func(f string, a ...any) { logs = append(logs, f) })
	eng.now = func() time.Time { return now }

	// 1. Non-Git boards (no workspace, plain non-git dir, nil worktree manager) record visible WorktreeNotes!
	_, _, err = eng.runOrContinueSession(ctx, cfgNoWS, stub.items[0], agents.Thread, "do work")
	if err != nil {
		t.Fatalf("cfgNoWS: %v", err)
	}
	fs.resultChans[0] <- session.ScheduledResult{Text: "done"}
	eng.wg.Wait()
	if !strings.Contains(fs.works[0].Text, "no worktree: board has no git repository") {
		t.Fatalf("expected no-git note in snapshot, got:\n%s", fs.works[0].Text)
	}
	viewNoWS, _ := svc.GetBoard(cfgNoWS.ID)
	if s := itemDetail(stub.items[0], viewNoWS, now); !strings.Contains(s, "no worktree: board has no git repository") {
		t.Fatalf("expected no-git note in itemDetail, got:\n%s", s)
	}
	if s := itemLine(stub.items[0], viewNoWS, now); !strings.Contains(s, "no worktree: board has no git repository") {
		t.Fatalf("expected no-git note in itemLine, got:\n%s", s)
	}

	_, _, err = eng.runOrContinueSession(ctx, cfgPlain, stub.items[0], agents.Thread, "do work")
	if err != nil {
		t.Fatalf("cfgPlain: %v", err)
	}
	fs.resultChans[1] <- session.ScheduledResult{Text: "done"}
	eng.wg.Wait()
	if !strings.Contains(fs.works[1].Text, "no worktree: workspace is not a git repository") || fs.works[1].Directory != plainDir {
		t.Fatalf("expected plain dir note, dir=%q text=%s", fs.works[1].Directory, fs.works[1].Text)
	}

	// Nil worktree manager records visible note.
	svcNoWT, _ := store.NewService(store.ServiceOptions{DataDir: dir, Registry: reg, Now: func() time.Time { return now }})
	engNoWT := newEngine(svcNoWT, fs, nil, nil)
	engNoWT.now = func() time.Time { return now }
	_, _, err = engNoWT.runOrContinueSession(ctx, cfgGit, stub.items[0], agents.Thread, "go")
	if err != nil {
		t.Fatalf("engNoWT: %v", err)
	}
	fs.resultChans[2] <- session.ScheduledResult{Text: "done"}
	engNoWT.wg.Wait()
	if !strings.Contains(fs.works[2].Text, "worktree manager unavailable") {
		t.Fatalf("expected unavailable note, got:\n%s", fs.works[2].Text)
	}
	// cleanupOrphanedBoardWorktrees with nil worktree manager is a safe no-op.
	engNoWT.cleanupOrphanedBoardWorktrees(ctx, nil)

	// 2. Session that leaves uncommitted changes marks worktree protected on completion!
	_, _, err = eng.runOrContinueSession(ctx, cfgGit, stub.items[0], agents.Thread, "edit")
	if err != nil {
		t.Fatalf("cfgGit dirty run: %v", err)
	}
	dirtyWTPath := fs.works[3].Directory
	_ = os.WriteFile(filepath.Join(dirtyWTPath, "uncommitted.txt"), []byte("wip"), 0o644)
	fs.resultChans[3] <- session.ScheduledResult{Text: "wip"}
	eng.wg.Wait()

	rtGit, _ := svc.Runtime(cfgGit.ID)
	wtState, ok := rtGit.Worktree("1")
	if !ok || !wtState.Protected || wtState.ProtectionReason != "uncommitted changes" {
		t.Fatalf("expected dirty worktree protected, got %+v (ok=%v)", wtState, ok)
	}
	sess1, _ := rtGit.Session("1", agents.Thread)
	if sess1.WorktreeNote != "worktree protected: uncommitted changes" {
		t.Fatalf("expected protected WorktreeNote on session, got %+v", sess1)
	}

	// awaitSession cleanup error path: corrupt wtMgr.Root while another run ends.
	_, _, err = eng.runOrContinueSession(ctx, cfgGit, stub.items[1], agents.Thread, "edit 2")
	if err != nil {
		t.Fatal(err)
	}
	wtMgr.Root = ""
	fs.resultChans[4] <- session.ScheduledResult{Text: "done"}
	eng.wg.Wait()
	wtMgr.Root = filepath.Join(dir, "wt")

	// 3. Aborted session reconciliation + orphaned ticket cleanup (clean removed, dirty protected & shown)!
	// Create worktree for item #3 and make it dirty, plus an aborted Active session for item #2.
	lease3, err := wtMgr.Acquire(ctx, worktree.AcquireRequest{BoardID: cfgGit.ID, RepoDir: repoDir, TicketKey: "3"})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(lease3.Path, "orphan-dirty.txt"), []byte("wip"), 0o644)
	_ = rtGit.PutSession(store.AgentSession{SessionID: "crashed-sess", ItemID: "2", AgentID: agents.Thread, Active: true, LastActive: now.Add(-time.Hour)})
	// Delete items #2 and #3 from the board (only item #1 remains).
	stub.items = stub.items[:1]

	// Create orphaned board worktrees (board "deleted-board" does not exist in config): one clean, one dirty.
	_, err = wtMgr.Acquire(ctx, worktree.AcquireRequest{BoardID: "deleted-board", RepoDir: repoDir, TicketKey: "clean-1"})
	if err != nil {
		t.Fatal(err)
	}
	orphanDirty, err := wtMgr.Acquire(ctx, worktree.AcquireRequest{BoardID: "deleted-board", RepoDir: repoDir, TicketKey: "dirty-1"})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(orphanDirty.Path, "dirty.txt"), []byte("x"), 0o644)

	eng.syncAll(ctx)

	// Aborted session was reconciled to Active=false with "session aborted", and its clean worktree #2 removed!
	sess2, _ := rtGit.Session("2", agents.Thread)
	if sess2.Active || sess2.Summary != "session aborted" {
		t.Fatalf("expected aborted session reconciled, got %+v", sess2)
	}
	if _, ok := rtGit.Worktree("2"); ok {
		t.Fatal("expected clean orphaned worktree #2 removed")
	}
	// Orphaned dirty worktree #3 is preserved, marked Orphaned+Protected, and rendered in boardOverview + itemDetail!
	ws3, ok := rtGit.Worktree("3")
	if !ok || !ws3.Orphaned || !ws3.Protected || !strings.Contains(ws3.ProtectionReason, "orphaned ticket:") {
		t.Fatalf("expected orphaned dirty worktree #3 protected, got %+v (ok=%v)", ws3, ok)
	}
	viewGit, _ := svc.GetBoard(cfgGit.ID)
	if ov := boardOverview(viewGit, now, ""); !strings.Contains(ov, "ORPHANED WORKTREES") || !strings.Contains(ov, "#3") {
		t.Fatalf("expected ORPHANED WORKTREES in boardOverview:\n%s", ov)
	}
	// Also test boardOverview with empty items + orphaned worktree, and itemLine/itemDetail with Orphaned flag.
	emptyWithOrphan := viewGit
	emptyWithOrphan.Items = nil
	if ov := boardOverview(emptyWithOrphan, now, ""); !strings.Contains(ov, "ORPHANED WORKTREES") {
		t.Fatalf("expected ORPHANED WORKTREES on empty board:\n%s", ov)
	}
	it3 := store.Item{ID: "3", Key: "b#3", Title: "Orphan"}
	if s := itemLine(it3, viewGit, now); !strings.Contains(s, "[orphaned]") {
		t.Fatalf("expected [orphaned] in itemLine: %s", s)
	}
	if s := itemDetail(it3, viewGit, now); !strings.Contains(s, "[orphaned]") {
		t.Fatalf("expected [orphaned] in itemDetail: %s", s)
	}

	// Deleted board: clean-1 removed, dirty-1 preserved & logged!
	delEntries, _ := wtMgr.List("deleted-board")
	if len(delEntries) != 1 || delEntries[0].TicketKey != "dirty-1" {
		t.Fatalf("expected only dirty-1 left on deleted-board, got %+v", delEntries)
	}

	// Error paths in cleanupOrphanedBoardWorktrees (List error and Cleanup error).
	wtMgr.Root = ""
	eng.cleanupOrphanedBoardWorktrees(ctx, nil)
	wtMgr.Root = filepath.Join(dir, "wt")
	// Register orphanDirty.Path as a protected base so List returns it and Cleanup fails.
	_, _ = wtMgr.EnsureRepo(ctx, "protected-helper", "", orphanDirty.Path, nil)
	eng.cleanupOrphanedBoardWorktrees(ctx, nil)

	// Remote board with missing read_account fails closed in prepareWorktree.
	cfgStore := store.NewConfigStore(dir)
	_ = cfgStore.Upsert(store.BoardConfig{ID: "gt-bad", Name: "GT", Source: store.SourceGitea, BaseURL: "http://gitea.local:3000", Repo: "a/b"})
	if _, _, _, _, err := eng.prepareWorktree(ctx, store.BoardConfig{ID: "gt-bad", Source: store.SourceGitea, BaseURL: "http://gitea.local:3000", Repo: "a/b"}, stub.items[0], rtGit, now); err == nil {
		t.Fatal("expected ReadGitAuth error in prepareWorktree")
	}

	// itemWorktreeNote ignores other items / empty notes and selects the latest session note.
	note := itemWorktreeNote(map[string]store.AgentSession{
		"99:x": {ItemID: "99", LastActive: now, WorktreeNote: "other"},
		"1:a":  {ItemID: "1", LastActive: now.Add(-time.Hour), WorktreeNote: "older"},
		"1:b":  {ItemID: "1", LastActive: now, WorktreeNote: "newer"},
	}, "1")
	if note != "newer" {
		t.Fatalf("itemWorktreeNote = %q, want newer", note)
	}
	if got := remoteCloneURL(store.BoardConfig{Source: store.SourceLocal}); got != "" {
		t.Fatalf("non-remote clone URL = %q", got)
	}
}
