// Package worktree manages isolated Git worktrees for board ticket sessions
// and statically protects managed base checkouts from direct modification.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// gitRunner executes git commands; tests may replace it to simulate transient
// mid-sequence failures.
var gitRunner = runGit

// Manager manages base repositories, per-ticket Git worktrees, and the set of
// protected base checkouts under Root.
//
// A Manager value with Root set is ready to use without calling New.
type Manager struct {
	// Root is the base directory where managed clones and worktrees are stored
	// (for example, filepath.Join(workspacesDir, ".ouro-boards")).
	Root string

	mu    sync.Mutex
	bases map[string]struct{}
	locks map[string]*sync.Mutex
}

// New returns a Manager rooted at root.
func New(root string) *Manager {
	return &Manager{Root: root}
}

// AcquireRequest describes a deterministic per-ticket worktree checkout.
type AcquireRequest struct {
	BoardID   string
	RepoDir   string
	TicketKey string
	Branch    string   // defaults to "ouro/ticket-<safeKey>"
	BaseRef   string   // defaults to "origin/HEAD", falling back to "HEAD"
	Env       []string // extra environment variables for git
}

// Lease represents an acquired worktree for a board ticket.
// Path is guaranteed never to equal or lie inside RepoDir.
type Lease struct {
	BoardID   string
	TicketKey string
	RepoDir   string
	Path      string
	Branch    string
}

// CleanupRequest describes a worktree cleanup operation.
type CleanupRequest struct {
	BoardID   string
	RepoDir   string
	TicketKey string
	Branch    string   // optional local branch hint when worktree directory is already gone
	Path      string   // optional; derived from Root/BoardID/TicketKey when empty
	Force     bool     // remove even when dirty or containing unpushed commits
	Env       []string // extra environment variables for git
}

// CleanupResult reports the outcome of Cleanup.
type CleanupResult struct {
	Path          string
	Branch        string
	Removed       bool
	BranchDeleted bool
	Protected     bool
	Reason        string
}

// Entry describes an existing managed worktree returned by List.
type Entry struct {
	BoardID   string
	TicketKey string
	Path      string
	Branch    string
	Dirty     bool
}

// EnsureRepo prepares a base repository for boardID and registers its
// canonical path as a protected base checkout.
//
// When localPath is non-empty, it validates that localPath is a real Git
// repository and runs "git fetch --prune" if any remote is configured.
// Otherwise it clones remoteURL into <Root>/<safeBoardID>/repo (or fetches
// updates if already cloned).
func (m *Manager) EnsureRepo(ctx context.Context, boardID, remoteURL, localPath string, env []string) (string, error) {
	safeBoard := sanitizeID(boardID)
	if safeBoard == "" {
		return "", errors.New("worktree: boardID is required")
	}

	if strings.TrimSpace(localPath) != "" {
		repoDir := resolvePath(localPath)
		if _, err := gitRunner(ctx, repoDir, env, "rev-parse", "--git-dir"); err != nil {
			return "", fmt.Errorf("worktree: %s is not a git repository: %w", repoDir, err)
		}
		if hasRemote(ctx, repoDir, env) {
			if _, err := gitRunner(ctx, repoDir, env, "fetch", "--prune"); err != nil {
				return "", fmt.Errorf("worktree: fetch %s: %w", repoDir, err)
			}
		}
		m.registerProtectedBase(repoDir)
		return repoDir, nil
	}

	if strings.TrimSpace(m.Root) == "" {
		return "", errors.New("worktree: manager Root is required")
	}
	if strings.TrimSpace(remoteURL) == "" {
		return "", errors.New("worktree: remoteURL or localPath is required")
	}

	unlock := m.lockFor("repo:" + safeBoard)
	defer unlock()

	repoDir := filepath.Join(resolvePath(m.Root), safeBoard, "repo")
	if _, err := gitRunner(ctx, repoDir, env, "rev-parse", "--git-dir"); err == nil {
		if _, err := gitRunner(ctx, repoDir, env, "fetch", "--prune"); err != nil {
			return "", fmt.Errorf("worktree: fetch %s: %w", repoDir, err)
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
			return "", fmt.Errorf("worktree: create repo parent: %w", err)
		}
		if _, err := gitRunner(ctx, "", env, "clone", remoteURL, repoDir); err != nil {
			return "", fmt.Errorf("worktree: clone %s: %w", remoteURL, err)
		}
	}

	canonical := resolvePath(repoDir)
	m.registerProtectedBase(canonical)
	return canonical, nil
}

// ProtectedBases returns a sorted snapshot of all registered protected base
// checkout paths.
func (m *Manager) ProtectedBases() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.bases))
	for base := range m.bases {
		out = append(out, base)
	}
	slices.Sort(out)
	return out
}

// IsProtectedBase reports whether path resolves to or lies inside any
// registered protected base checkout, resolving symlinks and ".." segments.
func (m *Manager) IsProtectedBase(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	return m.isProtectedResolved(resolvePath(path))
}

// AllowOnlyWorktree reports whether targetPath resolves inside worktreePath
// and neither worktreePath nor targetPath lies inside any registered protected
// base checkout.
func (m *Manager) AllowOnlyWorktree(worktreePath, targetPath string) bool {
	if strings.TrimSpace(worktreePath) == "" || strings.TrimSpace(targetPath) == "" {
		return false
	}
	wt := resolvePath(worktreePath)
	target := resolvePath(targetPath)
	if m.isProtectedResolved(wt) || m.isProtectedResolved(target) {
		return false
	}
	return isWithin(wt, target)
}

// Acquire returns a deterministic worktree Lease for (req.BoardID, req.TicketKey).
// Concurrent calls for the same ticket are serialized, while different tickets
// on the same repository proceed concurrently in separate worktrees.
func (m *Manager) Acquire(ctx context.Context, req AcquireRequest) (Lease, error) {
	if strings.TrimSpace(m.Root) == "" {
		return Lease{}, errors.New("worktree: manager Root is required")
	}
	safeBoard := sanitizeID(req.BoardID)
	if safeBoard == "" {
		return Lease{}, errors.New("worktree: boardID is required")
	}
	safeTicket := sanitizeID(req.TicketKey)
	if safeTicket == "" {
		return Lease{}, errors.New("worktree: ticketKey is required")
	}
	if strings.TrimSpace(req.RepoDir) == "" {
		return Lease{}, errors.New("worktree: repoDir is required")
	}

	repoDir := resolvePath(req.RepoDir)
	if _, err := gitRunner(ctx, repoDir, req.Env, "rev-parse", "--git-dir"); err != nil {
		return Lease{}, fmt.Errorf("worktree: %s is not a git repository: %w", repoDir, err)
	}
	m.registerProtectedBase(repoDir)

	wtPath := filepath.Join(resolvePath(m.Root), safeBoard, "worktrees", safeTicket)
	if isWithin(repoDir, resolvePath(wtPath)) {
		return Lease{}, fmt.Errorf("worktree: worktree path %s must not lie inside base repo %s", wtPath, repoDir)
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = "ouro/ticket-" + safeTicket
	}

	unlock := m.lockFor("ticket:" + safeBoard + "/" + safeTicket)
	defer unlock()

	if isValidWorktree(ctx, wtPath, req.Env) {
		currentBranch, err := gitRunner(ctx, wtPath, req.Env, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return Lease{}, fmt.Errorf("worktree: read branch for %s: %w", wtPath, err)
		}
		return Lease{
			BoardID:   req.BoardID,
			TicketKey: req.TicketKey,
			RepoDir:   repoDir,
			Path:      resolvePath(wtPath),
			Branch:    currentBranch,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return Lease{}, fmt.Errorf("worktree: create worktrees dir: %w", err)
	}

	repoUnlock := m.lockFor("git:" + repoDir)
	defer repoUnlock()

	switch {
	case refExists(ctx, repoDir, "refs/heads/"+branch, req.Env):
		if _, err := gitRunner(ctx, repoDir, req.Env, "worktree", "add", wtPath, branch); err != nil {
			return Lease{}, fmt.Errorf("worktree: add existing branch %s: %w", branch, err)
		}
	case refExists(ctx, repoDir, "refs/remotes/origin/"+branch, req.Env):
		if _, err := gitRunner(ctx, repoDir, req.Env, "worktree", "add", "-b", branch, "--track", wtPath, "origin/"+branch); err != nil {
			return Lease{}, fmt.Errorf("worktree: add remote branch %s: %w", branch, err)
		}
	default:
		baseRef := resolveBaseRef(ctx, repoDir, req.BaseRef, req.Env)
		if _, err := gitRunner(ctx, repoDir, req.Env, "worktree", "add", "--no-track", "-b", branch, wtPath, baseRef); err != nil {
			return Lease{}, fmt.Errorf("worktree: add branch %s from %s: %w", branch, baseRef, err)
		}
	}

	return Lease{
		BoardID:   req.BoardID,
		TicketKey: req.TicketKey,
		RepoDir:   repoDir,
		Path:      resolvePath(wtPath),
		Branch:    branch,
	}, nil
}

// DetectRepo inspects dir and reports whether it lies inside a Git repository,
// the canonical repository/worktree root, and whether dir is already a linked
// git worktree (as opposed to the main/base checkout).
func DetectRepo(ctx context.Context, dir string) (root string, isLinked bool, isGit bool) {
	if strings.TrimSpace(dir) == "" {
		return "", false, false
	}
	out, err := gitRunner(ctx, dir, nil, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", false, false
	}
	lines := strings.Split(out, "\n")
	if len(lines) < 3 {
		return "", false, false
	}
	root = resolvePath(lines[0])
	gitDir := resolvePath(lines[1])
	commonDir := resolvePath(lines[2])
	return root, gitDir != commonDir, true
}

// Cleanup safely removes a ticket worktree and deletes its local branch when it
// has no uncommitted changes and no unpushed commits (unless req.Force is true).
// Dirty or unpushed worktrees are preserved and reported with Protected: true.
func (m *Manager) Cleanup(ctx context.Context, req CleanupRequest) (CleanupResult, error) {
	wtPath, lockKey, err := m.resolveCleanupTarget(req)
	if err != nil {
		return CleanupResult{}, err
	}

	unlock := m.lockFor(lockKey)
	defer unlock()

	if m.isProtectedResolved(wtPath) {
		return CleanupResult{}, fmt.Errorf("worktree: refusing to clean up protected base checkout %s", wtPath)
	}

	if _, err := os.Stat(wtPath); os.IsNotExist(err) {
		var branchDeleted bool
		branch := strings.TrimSpace(req.Branch)
		if strings.TrimSpace(req.RepoDir) != "" {
			repoDir := resolvePath(req.RepoDir)
			if _, pruneErr := gitRunner(ctx, repoDir, req.Env, "worktree", "prune"); pruneErr != nil {
				return CleanupResult{}, fmt.Errorf("worktree: prune %s: %w", req.RepoDir, pruneErr)
			}
			if branch != "" {
				branchDeleted = deleteLocalBranch(ctx, repoDir, branch, req.Env)
			}
		}
		return CleanupResult{Path: wtPath, Branch: branch, Removed: false, BranchDeleted: branchDeleted}, nil
	}

	repoDir, err := resolveRepoForWorktree(ctx, req.RepoDir, wtPath, req.Env)
	if err != nil {
		return CleanupResult{}, err
	}

	branch, _ := gitRunner(ctx, wtPath, req.Env, "rev-parse", "--abbrev-ref", "HEAD")

	if !req.Force {
		dirty, err := isDirty(ctx, wtPath, req.Env)
		if err != nil {
			return CleanupResult{}, fmt.Errorf("worktree: check status %s: %w", wtPath, err)
		}
		if dirty {
			return CleanupResult{
				Path:      wtPath,
				Branch:    branch,
				Removed:   false,
				Protected: true,
				Reason:    "uncommitted changes",
			}, nil
		}

		unpushed, err := hasUnpushedCommits(ctx, wtPath, req.Env)
		if err != nil {
			return CleanupResult{}, fmt.Errorf("worktree: check unpushed commits %s: %w", wtPath, err)
		}
		if unpushed {
			return CleanupResult{
				Path:      wtPath,
				Branch:    branch,
				Removed:   false,
				Protected: true,
				Reason:    "unpushed commits",
			}, nil
		}
	}

	repoUnlock := m.lockFor("git:" + repoDir)
	defer repoUnlock()

	removeArgs := []string{"worktree", "remove"}
	if req.Force {
		removeArgs = append(removeArgs, "--force")
	}
	removeArgs = append(removeArgs, wtPath)
	if _, err := gitRunner(ctx, repoDir, req.Env, removeArgs...); err != nil {
		return CleanupResult{}, fmt.Errorf("worktree: remove %s: %w", wtPath, err)
	}
	if _, err := gitRunner(ctx, repoDir, req.Env, "worktree", "prune"); err != nil {
		return CleanupResult{}, fmt.Errorf("worktree: prune %s: %w", repoDir, err)
	}
	branchDeleted := deleteLocalBranch(ctx, repoDir, branch, req.Env)

	return CleanupResult{
		Path:          wtPath,
		Branch:        branch,
		Removed:       true,
		BranchDeleted: branchDeleted,
	}, nil
}

func deleteLocalBranch(ctx context.Context, repoDir, branch string, env []string) bool {
	if branch == "" || branch == "HEAD" {
		return false
	}
	baseBranch, _ := gitRunner(ctx, repoDir, env, "rev-parse", "--abbrev-ref", "HEAD")
	if branch == baseBranch {
		return false
	}
	if !refExists(ctx, repoDir, "refs/heads/"+branch, env) {
		return false
	}
	_, err := gitRunner(ctx, repoDir, env, "branch", "-D", branch)
	return err == nil
}

// List returns managed worktrees for boardID, or for all boards when boardID
// is empty.
func (m *Manager) List(boardID string) ([]Entry, error) {
	if strings.TrimSpace(m.Root) == "" {
		return nil, errors.New("worktree: manager Root is required")
	}

	root := resolvePath(m.Root)
	var boardIDs []string
	if strings.TrimSpace(boardID) != "" {
		safeBoard := sanitizeID(boardID)
		if safeBoard == "" {
			return nil, errors.New("worktree: boardID is invalid")
		}
		boardIDs = []string{safeBoard}
	} else {
		dirEntries, err := os.ReadDir(root)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("worktree: read root %s: %w", root, err)
		}
		for _, de := range dirEntries {
			if de.IsDir() {
				boardIDs = append(boardIDs, de.Name())
			}
		}
		slices.Sort(boardIDs)
	}

	ctx := context.Background()
	var entries []Entry
	for _, bID := range boardIDs {
		wtRoot := filepath.Join(root, bID, "worktrees")
		wtDirs, err := os.ReadDir(wtRoot)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("worktree: read worktrees dir %s: %w", wtRoot, err)
		}
		for _, de := range wtDirs {
			if !de.IsDir() {
				continue
			}
			wtPath := resolvePath(filepath.Join(wtRoot, de.Name()))
			branch, err := gitRunner(ctx, wtPath, nil, "rev-parse", "--abbrev-ref", "HEAD")
			if err != nil {
				continue
			}
			dirty, err := isDirty(ctx, wtPath, nil)
			if err != nil {
				continue
			}
			entries = append(entries, Entry{
				BoardID:   bID,
				TicketKey: de.Name(),
				Path:      wtPath,
				Branch:    branch,
				Dirty:     dirty,
			})
		}
	}

	slices.SortFunc(entries, func(a, b Entry) int {
		if c := strings.Compare(a.BoardID, b.BoardID); c != 0 {
			return c
		}
		return strings.Compare(a.TicketKey, b.TicketKey)
	})
	return entries, nil
}

func (m *Manager) registerProtectedBase(canonicalPath string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bases == nil {
		m.bases = make(map[string]struct{})
	}
	m.bases[canonicalPath] = struct{}{}
}

func (m *Manager) isProtectedResolved(resolved string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for base := range m.bases {
		if isWithin(base, resolved) {
			return true
		}
	}
	return false
}

func (m *Manager) lockFor(key string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = make(map[string]*sync.Mutex)
	}
	l, ok := m.locks[key]
	if !ok {
		l = &sync.Mutex{}
		m.locks[key] = l
	}
	m.mu.Unlock()

	l.Lock()
	return l.Unlock
}

func (m *Manager) resolveCleanupTarget(req CleanupRequest) (wtPath, lockKey string, err error) {
	safeBoard := sanitizeID(req.BoardID)
	safeTicket := sanitizeID(req.TicketKey)

	if strings.TrimSpace(req.Path) != "" {
		wtPath = resolvePath(req.Path)
		if safeBoard != "" && safeTicket != "" {
			return wtPath, "ticket:" + safeBoard + "/" + safeTicket, nil
		}
		return wtPath, "path:" + wtPath, nil
	}

	if strings.TrimSpace(m.Root) == "" {
		return "", "", errors.New("worktree: manager Root is required")
	}
	if safeBoard == "" || safeTicket == "" {
		return "", "", errors.New("worktree: path or boardID+ticketKey is required")
	}
	wtPath = resolvePath(filepath.Join(resolvePath(m.Root), safeBoard, "worktrees", safeTicket))
	return wtPath, "ticket:" + safeBoard + "/" + safeTicket, nil
}

func resolveRepoForWorktree(ctx context.Context, explicitRepo, wtPath string, env []string) (string, error) {
	if strings.TrimSpace(explicitRepo) != "" {
		return resolvePath(explicitRepo), nil
	}
	commonDir, err := gitRunner(ctx, wtPath, env, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("worktree: discover repo for %s: %w", wtPath, err)
	}
	return resolvePath(filepath.Dir(commonDir)), nil
}

func isValidWorktree(ctx context.Context, wtPath string, env []string) bool {
	if _, err := os.Stat(wtPath); err != nil {
		return false
	}
	out, err := gitRunner(ctx, wtPath, env, "rev-parse", "--is-inside-work-tree")
	return err == nil && out == "true"
}

func hasRemote(ctx context.Context, repoDir string, env []string) bool {
	out, err := gitRunner(ctx, repoDir, env, "remote")
	return err == nil && out != ""
}

func refExists(ctx context.Context, repoDir, ref string, env []string) bool {
	_, err := gitRunner(ctx, repoDir, env, "show-ref", "--verify", "--quiet", ref)
	return err == nil
}

func resolveBaseRef(ctx context.Context, repoDir, requested string, env []string) string {
	if strings.TrimSpace(requested) != "" {
		return strings.TrimSpace(requested)
	}
	if _, err := gitRunner(ctx, repoDir, env, "rev-parse", "--verify", "--quiet", "origin/HEAD"); err == nil {
		return "origin/HEAD"
	}
	return "HEAD"
}

func isDirty(ctx context.Context, wtPath string, env []string) (bool, error) {
	out, err := gitRunner(ctx, wtPath, env, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return out != "", nil
}

func hasUnpushedCommits(ctx context.Context, wtPath string, env []string) (bool, error) {
	if _, err := gitRunner(ctx, wtPath, env, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); err == nil {
		count, err := gitRunner(ctx, wtPath, env, "rev-list", "--count", "@{u}..HEAD")
		if err != nil {
			return false, err
		}
		return count != "0", nil
	}
	if !hasRemote(ctx, wtPath, env) {
		return false, nil
	}
	count, err := gitRunner(ctx, wtPath, env, "rev-list", "--count", "HEAD", "--not", "--remotes")
	if err != nil {
		return false, err
	}
	return count != "0", nil
}

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), env...)
	out, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		msg := redactEnvTokens(fmt.Sprintf("git %s: %s", strings.Join(args, " "), trimmed), env)
		return "", fmt.Errorf("%s: %w", msg, err)
	}
	return trimmed, nil
}

func redactEnvTokens(text string, env []string) string {
	for _, kv := range env {
		name, val, ok := strings.Cut(kv, "=")
		if ok && val != "" && strings.Contains(strings.ToUpper(name), "TOKEN") {
			text = strings.ReplaceAll(text, val, "[REDACTED]")
		}
	}
	return text
}

// SafeID returns the filesystem-safe identifier used for board and ticket
// directory names under Manager.Root.
func SafeID(raw string) string {
	return sanitizeID(raw)
}

func sanitizeID(raw string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.TrimSpace(raw) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if isAlnum || r == '_' || r == '-' {
			b.WriteRune(r)
			lastDash = r == '-'
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func resolvePath(p string) string {
	cleaned := filepath.Clean(p)
	if !filepath.IsAbs(cleaned) {
		if abs, err := filepath.Abs(cleaned); err == nil {
			cleaned = abs
		}
	}
	var tail []string
	cur := cleaned
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
		tail = append(tail, filepath.Base(cur))
		cur = filepath.Dir(cur)
	}
}

func isWithin(base, target string) bool {
	if base == target {
		return true
	}
	prefix := base
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(target, prefix)
}
