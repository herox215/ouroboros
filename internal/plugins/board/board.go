// Package board is the Multi-Board v2 plugin: it wires the Single-Source-of-Truth
// board.Service with all 5 board providers (local, markdown, gitea, github,
// gitlab), runs the proactive multi-board sync loop with @mention routing,
// optional trigger rules, prompt-cache warm-session reuse, mandatory git
// worktree isolation, owner/worker chat tools, and the /board TUI screen.
package board

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/agents"
	"ouroboros/internal/assistant"
	store "ouroboros/internal/board"
	"ouroboros/internal/board/gitea"
	"ouroboros/internal/board/github"
	"ouroboros/internal/board/gitlab"
	"ouroboros/internal/board/local"
	"ouroboros/internal/board/markdown"
	"ouroboros/internal/gitauth"
	"ouroboros/internal/home"
	"ouroboros/internal/session"
	"ouroboros/internal/worktree"
	"ouroboros/plugin"
)

const (
	defaultSyncEvery = time.Minute
	sessionTimeout   = 4 * time.Hour
)

// sessions is the subset of *session.Service used by the board engine.
type sessions interface {
	RunWork(context.Context, session.Work) (string, <-chan session.ScheduledResult, error)
	TellWork(id, text string) bool
	Notify(context.Context, string, string) error
}

type needs struct {
	Service *session.Service
	Builder assistant.Builder
}

// Plugin returns the Multi-Board v2 plugin for the profile in dir, using wt
// for isolated per-ticket git worktrees (may be nil).
func Plugin(dir home.Dir, wt *worktree.Manager) plugin.Plugin {
	return plugin.New("board", func(ctx *plugin.Context, n needs) error {
		accStore := accounts.NewStore(dir.Credentials())
		reg := store.NewRegistry()
		_ = local.Register(reg, string(dir))
		_ = markdown.Register(reg)
		_ = gitea.Register(reg, accStore.Token, nil)
		_ = github.Register(reg, accStore.Token, nil)
		_ = gitlab.Register(reg, accStore.Token, nil)

		svc, err := store.NewService(store.ServiceOptions{
			DataDir:         string(dir),
			LegacyBoardPath: dir.Board(),
			Registry:        reg,
			Accounts:        accStore,
			Agents:          dir.Agents(),
			Worktrees:       wt,
			ProfileName: func() string {
				cfg, _ := dir.Config()
				return cfg.Name
			},
			Now: time.Now,
		})
		if err != nil {
			return err
		}

		eng := newEngine(svc, n.Service, toolNames(n.Builder), dir.Log)
		svc.SetSyncHook(eng.processSync)
		n.Service.Apart = eng.apart
		plugin.Add(ctx, svc)
		plugin.Add(ctx, plugin.Serving{Start: eng.start, Stop: eng.stop})
		ctx.OnStop(eng.stop)
		hasBoards := func() bool {
			boards, err := svc.ListBoards()
			return err == nil && len(boards) > 0
		}
		for _, t := range eng.threadTools() {
			if t.Name != ToolBoardList {
				t.Ready = hasBoards
			}
			plugin.Add(ctx, t)
		}
		plugin.Add(ctx, eng.screen())
		return nil
	})
}

func toolNames(b assistant.Builder) func() []string {
	return func() []string {
		var names []string
		for _, t := range b.Available() {
			names = append(names, t.Name)
		}
		return names
	}
}

type engine struct {
	life       sync.Mutex
	svc        *store.Service
	sessions   sessions
	known      func() []string
	log        func(string, ...any)
	now        func() time.Time
	every      time.Duration
	warmWindow time.Duration
	runLimit   time.Duration

	root   context.Context
	cancel context.CancelFunc
	done   chan struct{}
	wg     sync.WaitGroup

	sessMu          sync.RWMutex
	knownSessions   map[string]struct{}
	runningSessions map[string]struct{}

	selectedBoard atomic.Int64
	selectedItem  atomic.Int64
}

func newEngine(svc *store.Service, s sessions, known func() []string, log func(string, ...any)) *engine {
	return &engine{
		svc:             svc,
		sessions:        s,
		known:           known,
		log:             log,
		now:             time.Now,
		every:           defaultSyncEvery,
		warmWindow:      store.DefaultWarmWindow,
		runLimit:        sessionTimeout,
		knownSessions:   make(map[string]struct{}),
		runningSessions: make(map[string]struct{}),
	}
}

func (b *engine) report(format string, args ...any) {
	if b.log != nil {
		b.log("board: "+format, args...)
	}
}

func (b *engine) apart(id string) bool {
	b.sessMu.RLock()
	_, ok := b.knownSessions[id]
	b.sessMu.RUnlock()
	return ok
}

func (b *engine) trackSession(id string) {
	b.sessMu.Lock()
	b.knownSessions[id] = struct{}{}
	b.sessMu.Unlock()
}

func (b *engine) setRunning(id string, active bool) {
	b.sessMu.Lock()
	if active {
		b.runningSessions[id] = struct{}{}
	} else {
		delete(b.runningSessions, id)
	}
	b.sessMu.Unlock()
}

func (b *engine) isRunning(id string) bool {
	b.sessMu.RLock()
	_, ok := b.runningSessions[id]
	b.sessMu.RUnlock()
	return ok
}

func (b *engine) start() {
	b.life.Lock()
	defer b.life.Unlock()
	if b.cancel != nil {
		return
	}
	b.root, b.cancel = context.WithCancel(context.Background())
	b.done = make(chan struct{})
	go b.loop(b.root, b.done)
}

func (b *engine) stop() {
	b.life.Lock()
	defer b.life.Unlock()
	if b.cancel == nil {
		return
	}
	b.cancel()
	<-b.done
	b.wg.Wait()
	b.cancel = nil
}

func (b *engine) loop(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	for {
		timer := time.NewTimer(b.every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		b.syncAll(ctx)
	}
}

// syncAll synchronizes every configured board, processes new @mentions and
// optional trigger rules, and cleans up finished, terminal, and orphaned worktrees.
func (b *engine) syncAll(ctx context.Context) {
	boards, err := b.svc.ListBoards()
	if err != nil {
		b.report("list boards: %v", err)
		return
	}
	for _, cfg := range boards {
		b.syncOne(ctx, cfg)
	}
	b.cleanupOrphanedBoardWorktrees(ctx, boards)
}

func (b *engine) syncOne(ctx context.Context, cfg store.BoardConfig) {
	res, err := b.svc.SyncBoard(ctx, cfg.ID)
	if err != nil {
		b.report("sync board %s: %v", cfg.ID, err)
		return
	}
	b.processSync(ctx, cfg, res)
}

func (b *engine) processSync(ctx context.Context, cfg store.BoardConfig, res store.SyncResult) {
	// Detach from short-lived HTTP request contexts (e.g. POST /api/board/sync)
	// so dispatched board sessions keep running after the HTTP response returns.
	runCtx := context.WithoutCancel(ctx)
	rt, _ := b.svc.Runtime(cfg.ID) // SyncBoard already opened and cached RuntimeStore.
	b.reconcileAbortedSessions(rt)
	for _, ev := range res.Events {
		key := ev.DedupKey()
		if rt.HasSeenEvent(key) {
			continue
		}
		_ = rt.MarkEventSeen(key, b.now().UTC())
		b.handleEvent(runCtx, cfg, ev)
	}
	b.cleanupTerminalWorktrees(runCtx, cfg, rt)
}

func (b *engine) handleEvent(ctx context.Context, cfg store.BoardConfig, ev store.BoardEvent) {
	item, err := b.svc.GetItem(cfg.ID, ev.ItemID)
	if err != nil {
		return
	}

	// 1. @mention routing when ListenMentions is enabled.
	if cfg.ListenMentions && strings.TrimSpace(ev.Text) != "" {
		agentList, err := b.svc.AgentsList()
		if err != nil {
			b.report("list agents: %v", err)
		} else {
			accList, _ := b.svc.ListAccounts()
			targets := store.MatchMentionedAgents(ev.Text, agentList, accList, cfg, b.svc.ProfileName())
			for _, tgt := range targets {
				if b.isSelf(cfg.ID, tgt.AgentID, ev) {
					continue
				}
				b.dispatch(ctx, cfg, item, ev, tgt.AgentID, fmt.Sprintf("@mention (%s)", tgt.Handle), ev.Text)
			}
		}
	}

	// 2. Optional trigger rules.
	for _, rule := range cfg.Rules {
		if !rule.Matches(ev) {
			continue
		}
		if b.isSelf(cfg.ID, rule.AgentID, ev) {
			continue
		}
		b.dispatch(ctx, cfg, item, ev, rule.AgentID, fmt.Sprintf("rule %q", rule.ID), rule.Prompt)
	}
}

func (b *engine) isSelf(boardID, agentID string, ev store.BoardEvent) bool {
	actor, _, _, err := b.svc.AuthorizeActor(boardID, agentID)
	if err != nil {
		return false
	}
	return store.IsSelfEvent(ev, actor)
}

func (b *engine) dispatch(ctx context.Context, cfg store.BoardConfig, item store.Item, ev store.BoardEvent, agentID, reason, instruction string) {
	if agentID == agents.Thread {
		title := fmt.Sprintf("Board %s %s", cfg.Name, item.Key)
		if err := b.sessions.Notify(ctx, title, mentionNotifyText(cfg, item, ev, reason)); err != nil {
			b.report("notify thread for %s/%s: %v", cfg.ID, item.ID, err)
		}
		return
	}
	if _, _, err := b.runOrContinueSession(ctx, cfg, item, agentID, instruction); err != nil {
		b.report("dispatch %s on %s/%s: %v", agentID, cfg.ID, item.ID, err)
	}
}

func (b *engine) runOrContinueSession(ctx context.Context, cfg store.BoardConfig, item store.Item, agentID, instruction string) (string, bool, error) {
	// Verify static authorization (and resolve actor git credentials for remote boards)
	// before starting or steering any session.
	actorAuth, err := b.svc.ActorGitAuth(cfg.ID, agentID)
	if err != nil {
		return "", false, err
	}
	rt, err := b.svc.Runtime(cfg.ID)
	if err != nil {
		return "", false, err
	}
	now := b.now().UTC()

	// Prompt-cache warm-session window (~30 min).
	var prevSummary string
	if sess, ok := rt.Session(item.ID, agentID); ok {
		prevSummary = sess.Summary
		if sess.SessionID != "" && sess.IsWarm(now, b.warmWindow) {
			if b.sessions.TellWork(sess.SessionID, steerMessage(cfg, item, instruction)) {
				sess.LastActive = now
				sess.Active = true
				_ = rt.PutSession(sess)
				b.trackSession(sess.SessionID)
				return sess.SessionID, true, nil
			}
		}
	}

	// Mandatory git worktree isolation for Git-backed boards; visible note when unavailable.
	workDir, branch, worktreeNote, managedWT, err := b.prepareWorktree(ctx, cfg, item, rt, now)
	if err != nil {
		return "", false, err
	}

	var tools []string
	if b.known != nil {
		tools = slices.DeleteFunc(b.known(), func(name string) bool { return name == assistant.ToolUserQuestion })
	}

	baseCtx := b.root
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(baseCtx, b.runLimit)
	sid, result, err := b.sessions.RunWork(runCtx, session.Work{
		Name:      fmt.Sprintf("%s %s (%s)", cfg.Name, item.Key, agentID),
		Text:      sessionSnapshotText(cfg, item, workDir, branch, worktreeNote, instruction, prevSummary, now),
		Directory: workDir,
		Ask:       true,
		Tools:     tools,
		Own:       b.workerTools(cfg.ID, agentID),
		Agent:     agentID,
		GitAuth:   actorAuth,
	})
	if err != nil {
		cancel()
		return "", false, err
	}

	b.trackSession(sid)
	b.setRunning(sid, true)
	_ = rt.PutSession(store.AgentSession{
		SessionID:    sid,
		ItemID:       item.ID,
		AgentID:      agentID,
		LastActive:   now,
		WorktreePath: workDir,
		Branch:       branch,
		WorktreeNote: worktreeNote,
		Active:       true,
	})

	b.wg.Add(1)
	go b.awaitSession(cancel, rt, cfg.ID, item.ID, agentID, sid, managedWT, result)
	return sid, false, nil
}

func (b *engine) prepareWorktree(ctx context.Context, cfg store.BoardConfig, item store.Item, rt *store.RuntimeStore, now time.Time) (workDir, branch, note string, managed bool, err error) {
	wt := b.svc.Worktrees()
	if wt == nil {
		return "", "", "no worktree: worktree manager unavailable", false, nil
	}
	ws := strings.TrimSpace(cfg.Workspace)
	if !cfg.Source.IsRemote() && ws == "" {
		return "", "", "no worktree: board has no git repository", false, nil
	}
	if !cfg.Source.IsRemote() && ws != "" {
		if info, statErr := os.Stat(ws); statErr == nil && info.IsDir() {
			if _, _, isGit := worktree.DetectRepo(ctx, ws); !isGit {
				return ws, "", "no worktree: workspace is not a git repository", false, nil
			}
		}
	}

	var readAuth *gitauth.Credentials
	var readEnv []string
	if cfg.Source.IsRemote() {
		readAuth, err = b.svc.ReadGitAuth(cfg.ID)
		if err != nil {
			return "", "", "", false, err
		}
		readEnv = readAuth.Env(nil)
	}

	remoteURL := remoteCloneURL(cfg)
	repoDir, err := wt.EnsureRepo(ctx, cfg.ID, remoteURL, ws, readEnv)
	if err != nil {
		return "", "", "", false, gitauth.WrapError("prepare repo for "+cfg.ID, readAuth, err)
	}
	lease, err := wt.Acquire(ctx, worktree.AcquireRequest{
		BoardID:   cfg.ID,
		RepoDir:   repoDir,
		TicketKey: item.ID,
		Branch:    preferredBranch(item),
		Env:       readEnv,
	})
	if err != nil {
		return "", "", "", false, gitauth.WrapError("acquire worktree for "+cfg.ID+"/"+item.ID, readAuth, err)
	}
	_ = rt.PutWorktree(store.WorktreeState{
		ItemID:  item.ID,
		Path:    lease.Path,
		Branch:  lease.Branch,
		RepoDir: repoDir,
		Created: now,
		Updated: now,
	})
	return lease.Path, lease.Branch, "", true, nil
}

func (b *engine) awaitSession(cancel context.CancelFunc, rt *store.RuntimeStore, boardID, itemID, agentID, sid string, managedWT bool, result <-chan session.ScheduledResult) {
	defer b.wg.Done()
	defer cancel()
	r := <-result
	b.setRunning(sid, false)
	summary := firstLine(r.Text)
	if r.Err != nil {
		summary = "error: " + firstLine(r.Err.Error())
	}
	now := b.now().UTC()
	sess, _ := rt.Session(itemID, agentID)
	sess.SessionID = sid
	sess.ItemID = itemID
	sess.AgentID = agentID
	sess.Active = false
	sess.LastActive = now
	sess.Summary = summary
	_ = rt.PutSession(sess)

	if managedWT && b.svc.Worktrees() != nil && !hasActiveSession(rt.Snapshot().Sessions, itemID) {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		res, err := b.svc.CleanupWorktree(cleanupCtx, boardID, itemID, false)
		cleanupCancel()
		switch {
		case err != nil:
			b.report("cleanup worktree %s/%s: %v", boardID, itemID, err)
		case res.Protected:
			sess.WorktreeNote = "worktree protected: " + res.Reason
			_ = rt.PutSession(sess)
		case res.Removed:
			sess.WorktreePath = ""
			sess.WorktreeNote = "worktree cleaned up"
			_ = rt.PutSession(sess)
		}
	}
}

func (b *engine) reconcileAbortedSessions(rt *store.RuntimeStore) {
	snap := rt.Snapshot()
	for _, sess := range snap.Sessions {
		if !sess.Active || b.isRunning(sess.SessionID) {
			continue
		}
		sess.Active = false
		if sess.Summary == "" {
			sess.Summary = "session aborted"
		}
		_ = rt.PutSession(sess)
	}
}

func (b *engine) cleanupTerminalWorktrees(ctx context.Context, cfg store.BoardConfig, rt *store.RuntimeStore) {
	wt := b.svc.Worktrees()
	if wt == nil {
		return
	}
	snap := rt.Snapshot()
	candidates := make(map[string]struct{}, len(snap.Worktrees))
	for itemID := range snap.Worktrees {
		candidates[itemID] = struct{}{}
	}
	if diskEntries, err := wt.List(cfg.ID); err == nil {
		for _, de := range diskEntries {
			candidates[de.TicketKey] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return
	}
	knownItems := make(map[string]bool, len(snap.Items))
	for _, it := range snap.Items {
		knownItems[it.ID] = true
	}
	for itemID := range candidates {
		if hasActiveSession(snap.Sessions, itemID) {
			continue
		}
		orphaned := !knownItems[itemID]
		res, err := b.svc.CleanupWorktree(ctx, cfg.ID, itemID, false)
		if err != nil {
			b.report("cleanup worktree %s/%s: %v", cfg.ID, itemID, err)
			continue
		}
		if res.Protected && orphaned {
			if ws, ok := rt.Worktree(itemID); ok {
				ws.Orphaned = true
				if !strings.HasPrefix(ws.ProtectionReason, "orphaned ticket:") {
					ws.ProtectionReason = "orphaned ticket: " + res.Reason
				}
				ws.Updated = b.now().UTC()
				_ = rt.PutWorktree(ws)
			}
			b.report("orphaned worktree %s/%s protected: %s", cfg.ID, itemID, res.Reason)
		}
	}
}

func (b *engine) cleanupOrphanedBoardWorktrees(ctx context.Context, boards []store.BoardConfig) {
	wt := b.svc.Worktrees()
	if wt == nil {
		return
	}
	entries, err := wt.List("")
	if err != nil {
		b.report("list worktrees for orphan cleanup: %v", err)
		return
	}
	known := make(map[string]bool, len(boards)+1)
	known["sessions"] = true
	for _, cfg := range boards {
		known[worktree.SafeID(cfg.ID)] = true
	}
	for _, e := range entries {
		if known[e.BoardID] {
			continue
		}
		res, err := wt.Cleanup(ctx, worktree.CleanupRequest{
			BoardID:   e.BoardID,
			TicketKey: e.TicketKey,
			Path:      e.Path,
		})
		if err != nil {
			b.report("cleanup orphaned worktree %s/%s: %v", e.BoardID, e.TicketKey, err)
			continue
		}
		if res.Protected {
			b.report("orphaned worktree %s/%s protected: %s", e.BoardID, e.TicketKey, res.Reason)
		}
	}
}

func hasActiveSession(sessions map[string]store.AgentSession, itemID string) bool {
	for _, s := range sessions {
		if s.ItemID == itemID && s.Active {
			return true
		}
	}
	return false
}

func preferredBranch(item store.Item) string {
	for _, r := range item.Reviews {
		if r.State == store.ReviewOpen && strings.TrimSpace(r.HeadBranch) != "" {
			return strings.TrimSpace(r.HeadBranch)
		}
	}
	return ""
}

func remoteCloneURL(cfg store.BoardConfig) string {
	if !cfg.Source.IsRemote() {
		return ""
	}
	return gitauth.CloneURL(string(cfg.Source), cfg.BaseURL, cfg.Repo)
}
