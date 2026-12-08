package session

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"ouroboros/internal/agents"
	"ouroboros/internal/worktree"
)

// sessionWorktreeBoard is the namespace used inside worktree.Manager for
// general (non-board) working sessions on Git repositories.
const sessionWorktreeBoard = "sessions"

type sessionWorktree struct {
	repoDir   string
	path      string
	branch    string
	protected bool
	reason    string
}

// isolateWorktree ensures that when s.Worktrees is configured, work targeting
// a Git repository base checkout runs in its own isolated git worktree rather
// than directly in the base checkout. When no worktree is possible (not a Git
// repository), it returns a visible note explaining why.
func (s *Service) isolateWorktree(ctx context.Context, sessionID, directory string) (dir string, wt *sessionWorktree, note string, err error) {
	if s.Worktrees == nil {
		return directory, nil, "", nil
	}
	target := directory
	if target == "" {
		target = s.Workspace
	}
	if strings.TrimSpace(target) == "" {
		return directory, nil, "no worktree: no git repository", nil
	}
	repoRoot, isLinked, isGit := worktree.DetectRepo(ctx, target)
	if !isGit {
		return directory, nil, "no worktree: directory is not a git repository", nil
	}
	if isLinked {
		return directory, nil, "", nil
	}
	baseRepo, err := s.Worktrees.EnsureRepo(ctx, sessionWorktreeBoard, "", repoRoot, nil)
	if err != nil {
		return "", nil, "", err
	}
	lease, err := s.Worktrees.Acquire(ctx, worktree.AcquireRequest{
		BoardID:   sessionWorktreeBoard,
		RepoDir:   baseRepo,
		TicketKey: sessionID,
		Branch:    "ouro/session-" + handle(sessionID),
	})
	if err != nil {
		return "", nil, "", err
	}
	effective := lease.Path
	if rel, relErr := filepath.Rel(repoRoot, target); relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		effective = filepath.Join(lease.Path, rel)
	}
	return effective, &sessionWorktree{
		repoDir: baseRepo,
		path:    lease.Path,
		branch:  lease.Branch,
	}, "", nil
}

// cleanupSessionWorktree safely removes wt (and its local branch) when clean
// and pushed, or marks it protected with a visible note when dirty/unpushed.
func (s *Service) cleanupSessionWorktree(sessionID string, wt *sessionWorktree) string {
	if s.Worktrees == nil || wt == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Worktrees.Cleanup(ctx, worktree.CleanupRequest{
		BoardID:   sessionWorktreeBoard,
		RepoDir:   wt.repoDir,
		TicketKey: sessionID,
		Branch:    wt.branch,
		Path:      wt.path,
	})
	if err != nil {
		return "worktree cleanup failed: " + err.Error()
	}
	if res.Protected {
		wt.protected = true
		wt.reason = res.Reason
		return "worktree protected: " + res.Reason
	}
	return "worktree cleaned up"
}

func sessionInfo(se *session, title string, running bool, last time.Time) Info {
	info := Info{
		ID:           se.id,
		Title:        title,
		Running:      running,
		Last:         last,
		Agent:        agents.Of(se.agent),
		WorktreeNote: se.worktreeNote,
	}
	if se.worktree != nil {
		info.WorktreeBranch = se.worktree.branch
		info.WorktreeProtected = se.worktree.protected
	}
	return info
}
