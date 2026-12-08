package session

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/assistant"
	"ouroboros/internal/gitauth"
	"ouroboros/internal/workdir"
	"ouroboros/internal/worktree"
)

func initTestGitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "init")
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestSessionGitAuthAndWorktreeLifecycle(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	repoDir := initTestGitRepo(t, filepath.Join(tmp, "repo"))
	subDir := filepath.Join(repoDir, "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonGitDir := filepath.Join(tmp, "notes")
	if err := os.MkdirAll(nonGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wtMgr := worktree.New(filepath.Join(tmp, ".ouro-boards"))

	creds, err := gitauth.New(accounts.Account{
		ID:       "acc-1",
		Name:     "Bot",
		Platform: accounts.PlatformGitea,
		BaseURL:  "http://gitea.local:3000",
		Username: "ouro-bot",
	}, "secret-tok-1")
	if err != nil {
		t.Fatal(err)
	}

	// 1. RunWork with GitAuth propagates credentials to both answer and delegated tasks,
	//    isolates Git base checkout into a worktree, and cleans up worktree + branch when clean.
	var mu sync.Mutex
	var seenDir string
	var seenAuth, seenTaskAuth *gitauth.Credentials
	var startOnce sync.Once
	taskDone := make(chan struct{})
	a := &fakeAgent{run: func(runCtx context.Context, _ string, _ func(assistant.Step), _ func(string)) (string, error) {
		mu.Lock()
		if seenDir == "" {
			seenDir = workdir.Of(runCtx)
			seenAuth = gitauth.Of(runCtx)
		}
		mu.Unlock()
		startOnce.Do(func() {
			if tasks := assistant.TasksOf(runCtx); tasks != nil {
				if _, err := tasks.Start([]assistant.Task{{
					Title: "bg",
					Run: func(tCtx context.Context) (string, error) {
						mu.Lock()
						seenTaskAuth = gitauth.Of(tCtx)
						mu.Unlock()
						close(taskDone)
						return "done", nil
					},
				}}); err != nil {
					t.Errorf("start task: %v", err)
				}
				<-taskDone
			}
		})
		return "ok", nil
	}}
	s := service(t, a)
	s.Worktrees = wtMgr

	id, result, err := s.RunWork(ctx, Work{
		Name:      "Git work",
		Text:      "work on repo",
		Directory: subDir,
		GitAuth:   creds,
	})
	if err != nil {
		t.Fatalf("RunWork: %v", err)
	}
	if out := scheduledResult(t, result); out.Err != nil {
		t.Fatalf("RunWork result: %+v", out)
	}
	mu.Lock()
	gotDir, gotAuth, gotTaskAuth := seenDir, seenAuth, seenTaskAuth
	mu.Unlock()
	if gotAuth != creds || gotTaskAuth != creds {
		t.Fatalf("expected gitauth propagated (main=%v, task=%v)", gotAuth, gotTaskAuth)
	}
	if gotDir == subDir || !strings.HasSuffix(gotDir, string(filepath.Separator)+"pkg") {
		t.Fatalf("expected isolated worktree subdir, got %q (base %q)", gotDir, subDir)
	}
	if !wtMgr.IsProtectedBase(repoDir) {
		t.Fatal("expected base checkout to be registered as protected")
	}
	// Clean worktree was removed on completion.
	if wts, _ := wtMgr.List(sessionWorktreeBoard); len(wts) != 0 {
		t.Fatalf("expected clean session worktree removed, still have %+v", wts)
	}
	// List reports cleanup note for the completed session.
	infos, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, info := range infos {
		if info.ID == id {
			found = true
			if info.WorktreeNote != "worktree cleaned up" {
				t.Fatalf("expected cleaned up note, got %+v", info)
			}
		}
	}
	if !found {
		t.Fatalf("session %s not in List", id)
	}

	// 2. Dirty session worktree is preserved as protected with visible note in Info.
	aDirty := &fakeAgent{run: func(runCtx context.Context, _ string, _ func(assistant.Step), _ func(string)) (string, error) {
		if d := workdir.Of(runCtx); d != "" {
			if err := os.WriteFile(filepath.Join(d, "wip.txt"), []byte("dirty"), 0o644); err != nil {
				return "", err
			}
		}
		return "left dirty", nil
	}}
	sDirty := service(t, aDirty)
	sDirty.Worktrees = wtMgr
	dirtyID, dirtyRes, err := sDirty.RunScheduled(ctx, "dirty job", "edit repo", repoDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if out := scheduledResult(t, dirtyRes); out.Err != nil {
		t.Fatalf("dirty RunScheduled: %+v", out)
	}
	dirtyInfos, err := sDirty.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var gotDirty Info
	for _, info := range dirtyInfos {
		if info.ID == dirtyID {
			gotDirty = info
		}
	}
	if !gotDirty.WorktreeProtected || !strings.Contains(gotDirty.WorktreeNote, "uncommitted changes") || gotDirty.WorktreeBranch == "" {
		t.Fatalf("expected protected worktree in Info, got %+v", gotDirty)
	}
	// Roster includes the visible worktree note for non-apart sessions.
	sDirty.mu.Lock()
	r := roster(time.Hour, sDirty.routable(), "")
	sDirty.mu.Unlock()
	if !strings.Contains(r, "worktree protected: uncommitted changes") {
		t.Fatalf("expected worktree note in roster, got:\n%s", r)
	}

	// 3. Linked worktree passed directly is reused as-is without nested worktree creation.
	existingLease, err := wtMgr.Acquire(ctx, worktree.AcquireRequest{BoardID: "board-x", RepoDir: repoDir, TicketKey: "T-1"})
	if err != nil {
		t.Fatal(err)
	}
	var linkedSeen string
	aLinked := &fakeAgent{run: func(runCtx context.Context, _ string, _ func(assistant.Step), _ func(string)) (string, error) {
		linkedSeen = workdir.Of(runCtx)
		return "ok", nil
	}}
	sLinked := service(t, aLinked)
	sLinked.Worktrees = wtMgr
	_, linkedRes, err := sLinked.RunWork(ctx, Work{Name: "linked", Text: "go", Directory: existingLease.Path})
	if err != nil {
		t.Fatal(err)
	}
	scheduledResult(t, linkedRes)
	if linkedSeen != existingLease.Path {
		t.Fatalf("expected existing linked worktree %q reused, got %q", existingLease.Path, linkedSeen)
	}

	// 4. Non-Git directory and empty workspace record visible "no worktree" notes.
	sNoGit := service(t, &fakeAgent{run: func(context.Context, string, func(assistant.Step), func(string)) (string, error) { return "ok", nil }})
	sNoGit.Worktrees = wtMgr
	nonGitID, nonGitRes, err := sNoGit.RunWork(ctx, Work{Name: "notes", Text: "go", Directory: nonGitDir})
	if err != nil {
		t.Fatal(err)
	}
	scheduledResult(t, nonGitRes)
	emptyID, emptyRes, err := sNoGit.RunWork(ctx, Work{Name: "empty", Text: "go"})
	if err != nil {
		t.Fatal(err)
	}
	scheduledResult(t, emptyRes)
	noGitInfos, _ := sNoGit.List(ctx)
	notesByID := map[string]string{}
	for _, info := range noGitInfos {
		notesByID[info.ID] = info.WorktreeNote
	}
	if !strings.Contains(notesByID[nonGitID], "not a git repository") {
		t.Fatalf("expected non-git note, got %q", notesByID[nonGitID])
	}
	if !strings.Contains(notesByID[emptyID], "no git repository") {
		t.Fatalf("expected empty workspace note, got %q", notesByID[emptyID])
	}

	// 5. Interactive session SetDirectory isolates into a worktree, cleans up on switch and Delete.
	sInteractive := service(t, &fakeAgent{})
	sInteractive.Worktrees = wtMgr
	sid, err := sInteractive.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := sInteractive.SetDirectory(ctx, sid, repoDir); err != nil {
		t.Fatalf("SetDirectory repo: %v", err)
	}
	sInteractive.mu.Lock()
	wt1 := sInteractive.sessions[sid].worktree
	sInteractive.mu.Unlock()
	if wt1 == nil || wt1.path == repoDir {
		t.Fatalf("expected isolated worktree from SetDirectory, got %+v", wt1)
	}
	// Switching to another directory cleans up the previous clean worktree.
	if err := sInteractive.SetDirectory(ctx, sid, nonGitDir); err != nil {
		t.Fatalf("SetDirectory nonGit: %v", err)
	}
	if _, err := os.Stat(wt1.path); !os.IsNotExist(err) {
		t.Fatalf("expected old session worktree cleaned up on SetDirectory switch, stat=%v", err)
	}
	// Switch back to repoDir, then Delete cleans up the worktree.
	if err := sInteractive.SetDirectory(ctx, sid, repoDir); err != nil {
		t.Fatalf("SetDirectory repo again: %v", err)
	}
	sInteractive.mu.Lock()
	wt2 := sInteractive.sessions[sid].worktree
	sInteractive.mu.Unlock()
	if err := sInteractive.Delete(ctx, sid); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(wt2.path); !os.IsNotExist(err) {
		t.Fatalf("expected session worktree cleaned up on Delete, stat=%v", err)
	}

	// 6. Error paths: EnsureRepo failure (broken remote), Acquire failure (empty manager Root),
	//    and cleanupSessionWorktree failure + nil guard.
	brokenRepo := initTestGitRepo(t, filepath.Join(tmp, "broken-repo"))
	cmd := exec.Command("git", "remote", "add", "origin", filepath.Join(tmp, "missing.git"))
	cmd.Dir = brokenRepo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, out)
	}
	if _, _, err := sInteractive.RunWork(ctx, Work{Name: "broken", Text: "go", Directory: brokenRepo}); err == nil {
		t.Fatal("expected EnsureRepo error for broken remote")
	}
	sidErr, _ := sInteractive.New(ctx)
	if err := sInteractive.SetDirectory(ctx, sidErr, brokenRepo); err == nil {
		t.Fatal("expected SetDirectory error for broken remote")
	}
	sBadWT := service(t, &fakeAgent{})
	sBadWT.Worktrees = &worktree.Manager{} // empty Root causes Acquire error
	if _, _, _, err := sBadWT.isolateWorktree(ctx, "s-err", repoDir); err == nil {
		t.Fatal("expected Acquire error for empty Root")
	}
	if note := sBadWT.cleanupSessionWorktree("s-err", nil); note != "" {
		t.Fatalf("expected empty note for nil wt, got %q", note)
	}
	if note := sBadWT.cleanupSessionWorktree("s-err", &sessionWorktree{path: repoDir}); !strings.Contains(note, "worktree cleanup failed") {
		t.Fatalf("expected cleanup failed note, got %q", note)
	}
}
