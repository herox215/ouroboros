package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func gitExec(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(context.Background(), dir, []string{
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	}, args...)
	if err != nil {
		t.Fatalf("git %v in %s failed: %v", args, dir, err)
	}
	return out
}

// initBareWithSeed creates a bare remote repo seeded with an initial commit on main.
func initBareWithSeed(t *testing.T) (bareDir, seedDir string) {
	t.Helper()
	tmp := t.TempDir()
	bareDir = filepath.Join(tmp, "remote.git")
	seedDir = filepath.Join(tmp, "seed")

	gitExec(t, "", "init", "--bare", "--initial-branch=main", bareDir)
	gitExec(t, "", "clone", bareDir, seedDir)
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitExec(t, seedDir, "add", "README.md")
	gitExec(t, seedDir, "commit", "-m", "initial commit")
	gitExec(t, seedDir, "push", "-u", "origin", "main")
	gitExec(t, bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	return bareDir, seedDir
}

// initLocalRepo creates a standalone local git repo with no remote.
func initLocalRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "local-repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitExec(t, dir, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dir, "main.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitExec(t, dir, "add", "main.txt")
	gitExec(t, dir, "commit", "-m", "init")
	return dir
}

func TestEnsureRepoCloneFetchAndLocal(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir := initBareWithSeed(t)

	root := filepath.Join(t.TempDir(), ".ouro-boards")
	mgr := New(root)

	// Auto-clone from bare remote.
	repoDir, err := mgr.EnsureRepo(ctx, "board/alpha", bareDir, "", nil)
	if err != nil {
		t.Fatalf("EnsureRepo clone: %v", err)
	}
	if !mgr.IsProtectedBase(repoDir) {
		t.Fatalf("expected cloned repo %s to be protected", repoDir)
	}

	// Push a new commit to bare remote, then EnsureRepo again should fetch updates.
	if err := os.WriteFile(filepath.Join(seedDir, "v2.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitExec(t, seedDir, "add", "v2.txt")
	gitExec(t, seedDir, "commit", "-m", "second")
	gitExec(t, seedDir, "push", "origin", "main")

	repoDir2, err := mgr.EnsureRepo(ctx, "board/alpha", bareDir, "", nil)
	if err != nil {
		t.Fatalf("EnsureRepo fetch: %v", err)
	}
	if repoDir2 != repoDir {
		t.Fatalf("expected same repoDir %s, got %s", repoDir, repoDir2)
	}
	if _, err := runGit(ctx, repoDir, nil, "rev-parse", "--verify", "origin/main"); err != nil {
		t.Fatalf("expected origin/main to exist after fetch: %v", err)
	}

	// Local repo with no remote.
	localNoRemote := initLocalRepo(t)
	localCanonical, err := mgr.EnsureRepo(ctx, "board-local", "", localNoRemote, nil)
	if err != nil {
		t.Fatalf("EnsureRepo local no remote: %v", err)
	}
	if !mgr.IsProtectedBase(localCanonical) {
		t.Fatalf("expected local repo %s to be protected", localCanonical)
	}

	// Local repo with remote triggers git fetch --prune.
	localWithRemote, err := mgr.EnsureRepo(ctx, "board-seed", "", seedDir, nil)
	if err != nil {
		t.Fatalf("EnsureRepo local with remote: %v", err)
	}

	bases := mgr.ProtectedBases()
	if len(bases) != 3 {
		t.Fatalf("expected 3 protected bases, got %v", bases)
	}
	if !slices.IsSorted(bases) {
		t.Fatalf("expected sorted protected bases, got %v", bases)
	}
	if !slices.Contains(bases, localWithRemote) {
		t.Fatalf("expected %s in protected bases %v", localWithRemote, bases)
	}
}

func TestProtectedBaseAndAllowOnlyWorktree(t *testing.T) {
	ctx := context.Background()
	bareDir, _ := initBareWithSeed(t)

	root := filepath.Join(t.TempDir(), ".ouro-boards")
	mgr := &Manager{Root: root}

	repoDir, err := mgr.EnsureRepo(ctx, "sec-board", bareDir, "", nil)
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	lease, err := mgr.Acquire(ctx, AcquireRequest{
		BoardID:   "sec-board",
		RepoDir:   repoDir,
		TicketKey: "SEC-1",
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if lease.Path == repoDir {
		t.Fatalf("lease path must never equal repoDir")
	}

	// Direct base and nested non-existent file inside base are protected.
	if !mgr.IsProtectedBase(repoDir) {
		t.Fatal("base itself must be protected")
	}
	if !mgr.IsProtectedBase(filepath.Join(repoDir, "nonexistent", "nested.go")) {
		t.Fatal("nested path inside base must be protected")
	}
	if mgr.IsProtectedBase("") {
		t.Fatal("empty path must not be protected")
	}
	if mgr.IsProtectedBase(lease.Path) {
		t.Fatal("worktree path must not be protected")
	}

	// Traversal via ".." into protected base is blocked.
	traversal := filepath.Join(lease.Path, "..", "..", "repo", "README.md")
	if !mgr.IsProtectedBase(traversal) {
		t.Fatalf("traversal %s must be detected as protected base", traversal)
	}
	if mgr.AllowOnlyWorktree(lease.Path, traversal) {
		t.Fatalf("AllowOnlyWorktree must deny traversal %s", traversal)
	}

	// Symlink inside worktree pointing into protected base is blocked.
	escapeLink := filepath.Join(lease.Path, "escape-link")
	if err := os.Symlink(repoDir, escapeLink); err != nil {
		t.Fatal(err)
	}
	if !mgr.IsProtectedBase(filepath.Join(escapeLink, "README.md")) {
		t.Fatal("symlink into base must be detected as protected base")
	}
	if mgr.AllowOnlyWorktree(lease.Path, filepath.Join(escapeLink, "README.md")) {
		t.Fatal("AllowOnlyWorktree must deny symlink into base")
	}

	// Normal file (existing or new) inside worktree is allowed.
	if !mgr.AllowOnlyWorktree(lease.Path, filepath.Join(lease.Path, "newdir", "file.go")) {
		t.Fatal("expected new file inside worktree to be allowed")
	}
	if !mgr.AllowOnlyWorktree(lease.Path, lease.Path) {
		t.Fatal("expected worktree root itself to be allowed")
	}

	// Empty paths, outside worktree, or protected worktreePath are denied.
	if mgr.AllowOnlyWorktree("", filepath.Join(lease.Path, "a")) {
		t.Fatal("empty worktreePath must be denied")
	}
	if mgr.AllowOnlyWorktree(lease.Path, "") {
		t.Fatal("empty targetPath must be denied")
	}
	if mgr.AllowOnlyWorktree(repoDir, filepath.Join(repoDir, "README.md")) {
		t.Fatal("AllowOnlyWorktree must deny protected base as worktreePath")
	}
	if mgr.AllowOnlyWorktree(lease.Path, t.TempDir()) {
		t.Fatal("AllowOnlyWorktree must deny unrelated directory")
	}

	// Relative path resolution works cleanly.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if rel := resolvePath("."); rel != resolvePath(wd) {
		t.Fatalf("expected resolvePath(.) == %s, got %s", resolvePath(wd), rel)
	}
	// Root slash case in isWithin.
	if !isWithin(string(filepath.Separator), "/tmp") {
		t.Fatal("expected /tmp to be within /")
	}
}

func TestAcquireConcurrentAndReuse(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir := initBareWithSeed(t)

	// Push an existing remote branch to test remote branch checkout.
	gitExec(t, seedDir, "checkout", "-b", "feature/remote-only")
	if err := os.WriteFile(filepath.Join(seedDir, "remote.txt"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitExec(t, seedDir, "add", "remote.txt")
	gitExec(t, seedDir, "commit", "-m", "remote branch commit")
	gitExec(t, seedDir, "push", "-u", "origin", "feature/remote-only")

	root := filepath.Join(t.TempDir(), ".ouro-boards")
	mgr := New(root)
	repoDir, err := mgr.EnsureRepo(ctx, "eng", bareDir, "", nil)
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}

	// Concurrent Acquire on 2 different tickets + concurrent duplicate Acquire on the same ticket.
	type res struct {
		lease Lease
		err   error
	}
	results := make([]res, 4)
	reqs := []AcquireRequest{
		{BoardID: "eng", RepoDir: repoDir, TicketKey: "PROJ-101"},
		{BoardID: "eng", RepoDir: repoDir, TicketKey: "PROJ-102"},
		{BoardID: "eng", RepoDir: repoDir, TicketKey: "PROJ-101"},
		{BoardID: "eng", RepoDir: repoDir, TicketKey: "PROJ-103", Branch: "feature/remote-only"},
	}

	var wg sync.WaitGroup
	for i, req := range reqs {
		wg.Add(1)
		go func(idx int, r AcquireRequest) {
			defer wg.Done()
			l, err := mgr.Acquire(ctx, r)
			results[idx] = res{lease: l, err: err}
		}(i, req)
	}
	wg.Wait()

	for i, r := range results {
		if r.err != nil {
			t.Fatalf("Acquire[%d] failed: %v", i, r.err)
		}
		if r.lease.Path == repoDir {
			t.Fatalf("Acquire[%d] returned base repoDir", i)
		}
	}
	if results[0].lease.Path != results[2].lease.Path {
		t.Fatalf("duplicate ticket acquire must return same path: %s vs %s", results[0].lease.Path, results[2].lease.Path)
	}
	if results[0].lease.Path == results[1].lease.Path {
		t.Fatalf("different tickets must get different worktrees: %s", results[0].lease.Path)
	}
	if results[0].lease.Branch != "ouro/ticket-PROJ-101" {
		t.Fatalf("unexpected default branch: %s", results[0].lease.Branch)
	}
	if results[3].lease.Branch != "feature/remote-only" {
		t.Fatalf("unexpected remote branch: %s", results[3].lease.Branch)
	}

	// Cleanup removes both worktree AND local branch.
	cleanRes, err := mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "eng",
		RepoDir:   repoDir,
		TicketKey: "PROJ-102",
	})
	if err != nil || !cleanRes.Removed || !cleanRes.BranchDeleted || cleanRes.Branch != "ouro/ticket-PROJ-102" {
		t.Fatalf("expected clean cleanup + branch deletion of PROJ-102, got %+v, err=%v", cleanRes, err)
	}
	if refExists(ctx, repoDir, "refs/heads/ouro/ticket-PROJ-102", nil) {
		t.Fatal("expected local branch ouro/ticket-PROJ-102 to be deleted after cleanup")
	}
	// Existing local branch checkout (e.g. pre-created branch).
	gitExec(t, repoDir, "branch", "ouro/ticket-PROJ-102")
	reacquired, err := mgr.Acquire(ctx, AcquireRequest{
		BoardID:   "eng",
		RepoDir:   repoDir,
		TicketKey: "PROJ-102",
	})
	if err != nil {
		t.Fatalf("re-acquire existing local branch: %v", err)
	}
	if reacquired.Branch != "ouro/ticket-PROJ-102" {
		t.Fatalf("expected branch ouro/ticket-PROJ-102, got %s", reacquired.Branch)
	}

	// Custom BaseRef and fallback to HEAD on local repo without origin/HEAD.
	localRepo := initLocalRepo(t)
	lLocal, err := mgr.Acquire(ctx, AcquireRequest{
		BoardID:   "local",
		RepoDir:   localRepo,
		TicketKey: "LOC-1",
	})
	if err != nil {
		t.Fatalf("Acquire on local repo (HEAD fallback): %v", err)
	}
	if lLocal.Branch != "ouro/ticket-LOC-1" {
		t.Fatalf("unexpected branch: %s", lLocal.Branch)
	}
	lExplicitBase, err := mgr.Acquire(ctx, AcquireRequest{
		BoardID:   "local",
		RepoDir:   localRepo,
		TicketKey: "LOC-2",
		BaseRef:   "main",
	})
	if err != nil {
		t.Fatalf("Acquire with explicit BaseRef: %v", err)
	}
	if lExplicitBase.Branch != "ouro/ticket-LOC-2" {
		t.Fatalf("unexpected branch: %s", lExplicitBase.Branch)
	}
}

func TestCleanupProtectionAndAutoPrune(t *testing.T) {
	ctx := context.Background()
	bareDir, _ := initBareWithSeed(t)

	root := filepath.Join(t.TempDir(), ".ouro-boards")
	mgr := New(root)
	repoDir, err := mgr.EnsureRepo(ctx, "ops", bareDir, "", nil)
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}

	lease, err := mgr.Acquire(ctx, AcquireRequest{
		BoardID:   "ops",
		RepoDir:   repoDir,
		TicketKey: "OPS-42",
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// 1. Dirty worktree is protected.
	dirtyFile := filepath.Join(lease.Path, "wip.txt")
	if err := os.WriteFile(dirtyFile, []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "ops",
		RepoDir:   repoDir,
		TicketKey: "OPS-42",
	})
	if err != nil {
		t.Fatalf("Cleanup dirty: %v", err)
	}
	if res.Removed || !res.Protected || res.Reason != "uncommitted changes" {
		t.Fatalf("expected dirty protection, got %+v", res)
	}

	// 2. Committed but unpushed (no upstream configured, remote origin exists) is protected.
	gitExec(t, lease.Path, "add", "wip.txt")
	gitExec(t, lease.Path, "commit", "-m", "wip commit")
	res, err = mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "ops",
		RepoDir:   repoDir,
		TicketKey: "OPS-42",
	})
	if err != nil {
		t.Fatalf("Cleanup unpushed (no upstream): %v", err)
	}
	if res.Removed || !res.Protected || res.Reason != "unpushed commits" {
		t.Fatalf("expected unpushed protection without upstream, got %+v", res)
	}

	// 3. Push branch with upstream, then add another unpushed commit -> protected via @{u}..HEAD.
	gitExec(t, lease.Path, "push", "-u", "origin", lease.Branch)
	if err := os.WriteFile(filepath.Join(lease.Path, "wip2.txt"), []byte("wip2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitExec(t, lease.Path, "add", "wip2.txt")
	gitExec(t, lease.Path, "commit", "-m", "second unpushed")
	res, err = mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "ops",
		RepoDir:   repoDir,
		TicketKey: "OPS-42",
	})
	if err != nil {
		t.Fatalf("Cleanup unpushed (with upstream): %v", err)
	}
	if res.Removed || !res.Protected || res.Reason != "unpushed commits" {
		t.Fatalf("expected unpushed protection with upstream, got %+v", res)
	}

	// 4. Push the second commit -> clean & pushed -> auto-removed and pruned!
	// Also test Cleanup with explicit Path and empty RepoDir (auto-discovers repo).
	gitExec(t, lease.Path, "push")
	res, err = mgr.Cleanup(ctx, CleanupRequest{
		Path: lease.Path,
	})
	if err != nil {
		t.Fatalf("Cleanup clean & pushed: %v", err)
	}
	if !res.Removed || res.Protected || !res.BranchDeleted || res.Branch != lease.Branch {
		t.Fatalf("expected removal + branch deletion of clean pushed worktree, got %+v", res)
	}
	if _, err := os.Stat(lease.Path); !os.IsNotExist(err) {
		t.Fatalf("expected worktree directory to be removed, stat err=%v", err)
	}
	if refExists(ctx, repoDir, "refs/heads/"+lease.Branch, nil) {
		t.Fatalf("expected local branch %s to be deleted", lease.Branch)
	}

	// 5. Cleanup of non-existent worktree is a no-op (and prunes when RepoDir is given).
	res, err = mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "ops",
		RepoDir:   repoDir,
		TicketKey: "OPS-42",
	})
	if err != nil || res.Removed || res.Protected {
		t.Fatalf("expected no-op for missing worktree, got %+v, err=%v", res, err)
	}

	// 6. Force cleanup removes a dirty worktree.
	leaseForce, err := mgr.Acquire(ctx, AcquireRequest{
		BoardID:   "ops",
		RepoDir:   repoDir,
		TicketKey: "OPS-99",
	})
	if err != nil {
		t.Fatalf("Acquire force: %v", err)
	}
	if err := os.WriteFile(filepath.Join(leaseForce.Path, "dirty.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "ops",
		TicketKey: "OPS-99",
		Path:      leaseForce.Path,
		Force:     true,
	})
	if err != nil || !res.Removed {
		t.Fatalf("expected forced removal, got %+v, err=%v", res, err)
	}

	// 7. Local repo without any remote can be cleaned up when clean.
	localRepo := initLocalRepo(t)
	lLocal, err := mgr.Acquire(ctx, AcquireRequest{
		BoardID:   "local-clean",
		RepoDir:   localRepo,
		TicketKey: "L-1",
	})
	if err != nil {
		t.Fatalf("Acquire local: %v", err)
	}
	res, err = mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "local-clean",
		RepoDir:   localRepo,
		TicketKey: "L-1",
	})
	if err != nil || !res.Removed {
		t.Fatalf("expected clean local worktree %s to be removed, got %+v, err=%v", lLocal.Path, res, err)
	}
}

func TestList(t *testing.T) {
	ctx := context.Background()
	localRepo := initLocalRepo(t)
	root := filepath.Join(t.TempDir(), ".ouro-boards")
	mgr := New(root)

	// Non-existent root returns empty slice without error.
	empty, err := mgr.List("")
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected empty list for missing root, got %v, err=%v", empty, err)
	}

	l1, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "b-board", RepoDir: localRepo, TicketKey: "T-2"})
	if err != nil {
		t.Fatal(err)
	}
	l2, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "a-board", RepoDir: localRepo, TicketKey: "T-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "a-board", RepoDir: localRepo, TicketKey: "T-0"}); err != nil {
		t.Fatal(err)
	}

	// Make one worktree dirty.
	if err := os.WriteFile(filepath.Join(l1.Path, "dirty.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Add a regular file and a non-git subdir inside worktrees to ensure List skips them cleanly.
	if err := os.WriteFile(filepath.Join(root, "a-board", "worktrees", "stray.txt"), []byte("ignore"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a-board", "worktrees", "not-a-repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Add a board dir with no worktrees subdir, plus a regular file at root level.
	if err := os.MkdirAll(filepath.Join(root, "empty-board"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "stray-root-file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	all, err := mgr.List("")
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 entries, got %+v", all)
	}
	if all[0].BoardID != "a-board" || all[0].TicketKey != "T-0" || all[0].Dirty {
		t.Fatalf("unexpected entry[0]: %+v", all[0])
	}
	if all[1].BoardID != "a-board" || all[1].TicketKey != "T-1" || all[1].Path != l2.Path {
		t.Fatalf("unexpected entry[1]: %+v", all[1])
	}
	if all[2].BoardID != "b-board" || all[2].TicketKey != "T-2" || !all[2].Dirty {
		t.Fatalf("unexpected entry[2]: %+v", all[2])
	}

	onlyB, err := mgr.List("b-board")
	if err != nil {
		t.Fatalf("List b-board: %v", err)
	}
	if len(onlyB) != 1 || onlyB[0].TicketKey != "T-2" {
		t.Fatalf("unexpected List(b-board): %+v", onlyB)
	}
}

func TestValidationAndErrorPaths(t *testing.T) {
	ctx := context.Background()
	bareDir, _ := initBareWithSeed(t)
	localRepo := initLocalRepo(t)
	notARepo := t.TempDir()

	// Empty manager root errors.
	emptyMgr := &Manager{}
	if _, err := emptyMgr.EnsureRepo(ctx, "", "", "", nil); err == nil {
		t.Fatal("expected error for empty boardID")
	}
	if _, err := emptyMgr.EnsureRepo(ctx, "b", bareDir, "", nil); err == nil {
		t.Fatal("expected error for empty Root")
	}
	if _, err := emptyMgr.Acquire(ctx, AcquireRequest{BoardID: "b", RepoDir: localRepo, TicketKey: "T-1"}); err == nil {
		t.Fatal("expected error for empty Root in Acquire")
	}
	if _, err := emptyMgr.Cleanup(ctx, CleanupRequest{BoardID: "b", TicketKey: "T-1"}); err == nil {
		t.Fatal("expected error for empty Root in Cleanup")
	}
	if _, err := emptyMgr.List(""); err == nil {
		t.Fatal("expected error for empty Root in List")
	}

	root := filepath.Join(t.TempDir(), ".ouro-boards")
	mgr := New(root)

	// EnsureRepo errors.
	if _, err := mgr.EnsureRepo(ctx, "b", "", notARepo, nil); err == nil {
		t.Fatal("expected error for non-git localPath")
	}
	if _, err := mgr.EnsureRepo(ctx, "b", "", "", nil); err == nil {
		t.Fatal("expected error when both remoteURL and localPath are empty")
	}
	if _, err := mgr.EnsureRepo(ctx, "b", filepath.Join(t.TempDir(), "missing.git"), "", nil); err == nil {
		t.Fatal("expected clone error for missing remote")
	}

	// Local repo with broken remote triggers fetch error.
	brokenLocal := initLocalRepo(t)
	gitExec(t, brokenLocal, "remote", "add", "origin", filepath.Join(t.TempDir(), "does-not-exist.git"))
	if _, err := mgr.EnsureRepo(ctx, "broken-local", "", brokenLocal, nil); err == nil {
		t.Fatal("expected fetch error for broken local remote")
	}

	// Cloned repo with broken remote triggers fetch error on second EnsureRepo.
	clonedRepo, err := mgr.EnsureRepo(ctx, "broken-clone", bareDir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	gitExec(t, clonedRepo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	if _, err := mgr.EnsureRepo(ctx, "broken-clone", bareDir, "", nil); err == nil {
		t.Fatal("expected fetch error on existing cloned repo with broken remote")
	}

	// Root as a file causes MkdirAll error in EnsureRepo and Acquire, and ReadDir error in List.
	fileAsRoot := filepath.Join(t.TempDir(), "rootfile")
	if err := os.WriteFile(fileAsRoot, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	badRootMgr := New(fileAsRoot)
	if _, err := badRootMgr.EnsureRepo(ctx, "b", bareDir, "", nil); err == nil {
		t.Fatal("expected MkdirAll error in EnsureRepo")
	}
	if _, err := badRootMgr.Acquire(ctx, AcquireRequest{BoardID: "b", RepoDir: localRepo, TicketKey: "T-1"}); err == nil {
		t.Fatal("expected MkdirAll error in Acquire")
	}
	if _, err := badRootMgr.List(""); err == nil {
		t.Fatal("expected ReadDir error in List for file root")
	}

	// Worktrees path as a file causes ReadDir error in List(boardID).
	fileWtBoard := filepath.Join(root, "bad-wt-board")
	if err := os.MkdirAll(fileWtBoard, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileWtBoard, "worktrees"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.List("bad-wt-board"); err == nil {
		t.Fatal("expected ReadDir error for worktrees file")
	}
	if _, err := mgr.List("///"); err == nil {
		t.Fatal("expected error for invalid boardID in List")
	}

	// Acquire validation errors.
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "///", RepoDir: localRepo, TicketKey: "T-1"}); err == nil {
		t.Fatal("expected error for invalid boardID")
	}
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "b", RepoDir: localRepo, TicketKey: "///"}); err == nil {
		t.Fatal("expected error for invalid ticketKey")
	}
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "b", RepoDir: "", TicketKey: "T-1"}); err == nil {
		t.Fatal("expected error for empty repoDir")
	}
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "b", RepoDir: notARepo, TicketKey: "T-1"}); err == nil {
		t.Fatal("expected error for non-git repoDir")
	}

	// Worktree inside base repo is rejected.
	insideMgr := New(filepath.Join(localRepo, ".ouro-boards"))
	if _, err := insideMgr.Acquire(ctx, AcquireRequest{BoardID: "b", RepoDir: localRepo, TicketKey: "T-1"}); err == nil {
		t.Fatal("expected error when worktree path lies inside base repo")
	}

	// Worktree add errors:
	// 1. Existing local branch already checked out in base repo ("main").
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "err-b", RepoDir: localRepo, TicketKey: "T-main", Branch: "main"}); err == nil {
		t.Fatal("expected error adding branch already checked out in base repo")
	}
	// 2. Invalid BaseRef.
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "err-b", RepoDir: localRepo, TicketKey: "T-badref", BaseRef: "no-such-ref"}); err == nil {
		t.Fatal("expected error for invalid BaseRef")
	}
	// 3. Remote branch add failure when target path is occupied by a non-git file.
	bare2, seed2 := initBareWithSeed(t)
	gitExec(t, seed2, "checkout", "-b", "rem-err")
	gitExec(t, seed2, "push", "-u", "origin", "rem-err")
	repo2, err := mgr.EnsureRepo(ctx, "rem-err-board", bare2, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	occupiedPath := filepath.Join(root, "rem-err-board", "worktrees", "T-occ")
	if err := os.MkdirAll(filepath.Dir(occupiedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(occupiedPath, []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "rem-err-board", RepoDir: repo2, TicketKey: "T-occ", Branch: "rem-err"}); err == nil {
		t.Fatal("expected error adding remote branch onto occupied file path")
	}

	// Cleanup validation and error paths.
	if _, err := mgr.Cleanup(ctx, CleanupRequest{BoardID: "b"}); err == nil {
		t.Fatal("expected error when neither path nor boardID+ticketKey provided")
	}
	if _, err := mgr.Cleanup(ctx, CleanupRequest{Path: repo2}); err == nil {
		t.Fatal("expected refusal to clean up protected base checkout")
	}
	if _, err := mgr.Cleanup(ctx, CleanupRequest{Path: filepath.Join(t.TempDir(), "missing"), RepoDir: notARepo}); err == nil {
		t.Fatal("expected prune error when RepoDir is not a git repo")
	}
	if _, err := mgr.Cleanup(ctx, CleanupRequest{Path: notARepo}); err == nil {
		t.Fatal("expected discover repo error for non-git path")
	}
	if _, err := mgr.Cleanup(ctx, CleanupRequest{Path: notARepo, RepoDir: localRepo}); err == nil {
		t.Fatal("expected status check error for non-git path with explicit RepoDir")
	}
	if _, err := mgr.Cleanup(ctx, CleanupRequest{Path: notARepo, RepoDir: localRepo, Force: true}); err == nil {
		t.Fatal("expected worktree remove error for non-worktree path")
	}
}

func TestMidSequenceGitFailures(t *testing.T) {
	ctx := context.Background()
	bareDir, _ := initBareWithSeed(t)
	root := filepath.Join(t.TempDir(), ".ouro-boards")
	mgr := New(root)

	repoDir, err := mgr.EnsureRepo(ctx, "fail-board", bareDir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "fail-board", RepoDir: repoDir, TicketKey: "F-1"})
	if err != nil {
		t.Fatal(err)
	}

	withMockGit := func(t *testing.T, fn func(ctx context.Context, dir string, env []string, args ...string) (string, error)) {
		t.Helper()
		orig := gitRunner
		gitRunner = fn
		t.Cleanup(func() { gitRunner = orig })
	}

	t.Run("Acquire read branch fails on valid worktree", func(t *testing.T) {
		withMockGit(t, func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
			if len(args) >= 2 && args[0] == "rev-parse" && args[1] == "--abbrev-ref" {
				return "", errors.New("boom-branch")
			}
			return runGit(ctx, dir, env, args...)
		})
		if _, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "fail-board", RepoDir: repoDir, TicketKey: "F-1"}); err == nil || !strings.Contains(err.Error(), "boom-branch") {
			t.Fatalf("expected boom-branch error, got %v", err)
		}
	})

	t.Run("Cleanup unpushed rev-list fails without upstream", func(t *testing.T) {
		withMockGit(t, func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
			if len(args) >= 1 && args[0] == "rev-list" {
				return "", errors.New("boom-revlist-no-u")
			}
			return runGit(ctx, dir, env, args...)
		})
		if _, err := mgr.Cleanup(ctx, CleanupRequest{BoardID: "fail-board", RepoDir: repoDir, TicketKey: "F-1"}); err == nil || !strings.Contains(err.Error(), "boom-revlist-no-u") {
			t.Fatalf("expected boom-revlist-no-u error, got %v", err)
		}
	})

	t.Run("Cleanup unpushed rev-list fails with upstream", func(t *testing.T) {
		withMockGit(t, func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
			if len(args) >= 3 && args[0] == "rev-parse" && args[2] == "--symbolic-full-name" {
				return "origin/main", nil
			}
			if len(args) >= 1 && args[0] == "rev-list" {
				return "", errors.New("boom-revlist-u")
			}
			return runGit(ctx, dir, env, args...)
		})
		if _, err := mgr.Cleanup(ctx, CleanupRequest{BoardID: "fail-board", RepoDir: repoDir, TicketKey: "F-1"}); err == nil || !strings.Contains(err.Error(), "boom-revlist-u") {
			t.Fatalf("expected boom-revlist-u error, got %v", err)
		}
	})

	t.Run("List skips entry when status fails", func(t *testing.T) {
		withMockGit(t, func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
			if len(args) >= 1 && args[0] == "status" {
				return "", errors.New("boom-status")
			}
			return runGit(ctx, dir, env, args...)
		})
		entries, err := mgr.List("fail-board")
		if err != nil {
			t.Fatalf("List should skip failing status entry, got err=%v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 entries when status fails, got %+v", entries)
		}
	})

	t.Run("Cleanup prune fails after remove", func(t *testing.T) {
		withMockGit(t, func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
			if len(args) >= 2 && args[0] == "worktree" && args[1] == "prune" {
				return "", errors.New("boom-prune")
			}
			return runGit(ctx, dir, env, args...)
		})
		if _, err := mgr.Cleanup(ctx, CleanupRequest{Path: lease.Path, RepoDir: repoDir}); err == nil || !strings.Contains(err.Error(), "boom-prune") {
			t.Fatalf("expected boom-prune error, got %v", err)
		}
	})
}

func TestDetectRepoBranchCleanupAndTokenRedaction(t *testing.T) {
	ctx := context.Background()
	localRepo := initLocalRepo(t)
	notGit := t.TempDir()

	if _, _, isGit := DetectRepo(ctx, ""); isGit {
		t.Fatal("empty dir should not be git")
	}
	if _, _, isGit := DetectRepo(ctx, notGit); isGit {
		t.Fatal("non-git dir should not be git")
	}

	sub := filepath.Join(localRepo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	root, linked, isGit := DetectRepo(ctx, sub)
	if !isGit || linked || root != resolvePath(localRepo) {
		t.Fatalf("DetectRepo base subdir = (%q, linked=%v, isGit=%v)", root, linked, isGit)
	}

	mgr := New(filepath.Join(t.TempDir(), ".ouro-boards"))
	lease, err := mgr.Acquire(ctx, AcquireRequest{BoardID: "b", RepoDir: localRepo, TicketKey: "T-1"})
	if err != nil {
		t.Fatal(err)
	}
	wtRoot, wtLinked, wtGit := DetectRepo(ctx, lease.Path)
	if !wtGit || !wtLinked || wtRoot != lease.Path {
		t.Fatalf("DetectRepo linked worktree = (%q, linked=%v, isGit=%v)", wtRoot, wtLinked, wtGit)
	}

	// Malformed rev-parse output (<3 lines) returns false.
	t.Run("DetectRepo short output", func(t *testing.T) {
		orig := gitRunner
		gitRunner = func(context.Context, string, []string, ...string) (string, error) {
			return "only-one-line", nil
		}
		t.Cleanup(func() { gitRunner = orig })
		if _, _, ok := DetectRepo(ctx, localRepo); ok {
			t.Fatal("expected false for short rev-parse output")
		}
	})

	// Missing worktree directory with stale local branch hint deletes the branch.
	gitExec(t, localRepo, "branch", "ouro/stale-branch")
	res, err := mgr.Cleanup(ctx, CleanupRequest{
		BoardID:   "b",
		RepoDir:   localRepo,
		TicketKey: "missing-dir",
		Branch:    "ouro/stale-branch",
	})
	if err != nil || res.Removed || !res.BranchDeleted {
		t.Fatalf("expected stale branch deleted, got %+v, err=%v", res, err)
	}
	if refExists(ctx, localRepo, "refs/heads/ouro/stale-branch", nil) {
		t.Fatal("expected stale branch to be deleted")
	}

	// deleteLocalBranch guards: empty/HEAD, checked-out base branch, non-existent branch.
	if deleteLocalBranch(ctx, localRepo, "", nil) || deleteLocalBranch(ctx, localRepo, "HEAD", nil) {
		t.Fatal("expected false for empty/HEAD")
	}
	if deleteLocalBranch(ctx, localRepo, "main", nil) {
		t.Fatal("must never delete base checkout's current branch")
	}
	if deleteLocalBranch(ctx, localRepo, "does-not-exist", nil) {
		t.Fatal("expected false for nonexistent branch")
	}

	// runGit redacts any TOKEN env var from error messages.
	_, err = runGit(ctx, localRepo, []string{"OURO_GIT_TOKEN=secret_xyz_789"}, "rev-parse", "--verify", "secret_xyz_789")
	if err == nil {
		t.Fatal("expected git error")
	}
	if strings.Contains(err.Error(), "secret_xyz_789") || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected token redacted in runGit error, got: %v", err)
	}
	if SafeID("board/alpha.1") != "board-alpha-1" {
		t.Fatalf("SafeID = %q", SafeID("board/alpha.1"))
	}
}
