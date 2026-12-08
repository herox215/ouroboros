// Package board is the Multi-Board v2 plugin: it wires the Single-Source-of-Truth
// board.Service with all 5 board providers (local, markdown, gitea, github,
// gitlab), runs the proactive multi-board sync loop with @mention routing,
// optional trigger rules, prompt-cache warm-session reuse, mandatory git
// worktree isolation, owner/worker chat tools, and the /board TUI screen.
package board

import (
	"context"
	"fmt"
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
		n.Service.Apart = eng.apart
		plugin.Add(ctx, svc)
		plugin.Add(ctx, plugin.Serving{Start: eng.start, Stop: eng.stop})
		ctx.OnStop(eng.stop)
		for _, t := range eng.threadTools() {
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

	sessMu        sync.RWMutex
	knownSessions map[string]struct{}

	selectedBoard atomic.Int64
	selectedItem  atomic.Int64
}

func newEngine(svc *store.Service, s sessions, known func() []string, log func(string, ...any)) *engine {
	return &engine{
		svc:           svc,
		sessions:      s,
		known:         known,
		log:           log,
		now:           time.Now,
		every:         defaultSyncEvery,
		warmWindow:    store.DefaultWarmWindow,
		runLimit:      sessionTimeout,
		knownSessions: make(map[string]struct{}),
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
// optional trigger rules, and cleans up worktrees for terminal-lane tickets.
func (b *engine) syncAll(ctx context.Context) {
	boards, err := b.svc.ListBoards()
	if err != nil {
		b.report("list boards: %v", err)
		return
	}
	for _, cfg := range boards {
		b.syncOne(ctx, cfg)
	}
}

func (b *engine) syncOne(ctx context.Context, cfg store.BoardConfig) {
	res, err := b.svc.SyncBoard(ctx, cfg.ID)
	if err != nil {
		b.report("sync board %s: %v", cfg.ID, err)
		return
	}
	rt, _ := b.svc.Runtime(cfg.ID) // SyncBoard already opened and cached RuntimeStore.
	for _, ev := range res.Events {
		key := ev.DedupKey()
		if rt.HasSeenEvent(key) {
			continue
		}
		_ = rt.MarkEventSeen(key, b.now().UTC())
		b.handleEvent(ctx, cfg, ev)
	}
	b.cleanupTerminalWorktrees(ctx, cfg, rt)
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
	// Verify static authorization before starting or steering any session.
	if _, _, _, err := b.svc.AuthorizeActor(cfg.ID, agentID); err != nil {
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

	// Mandatory git worktree isolation for Git-backed boards.
	var workDir, branch string
	if wt := b.svc.Worktrees(); wt != nil && (strings.TrimSpace(cfg.Workspace) != "" || cfg.Source.IsRemote()) {
		remoteURL := remoteCloneURL(cfg)
		repoDir, err := wt.EnsureRepo(ctx, cfg.ID, remoteURL, cfg.Workspace, nil)
		if err != nil {
			return "", false, fmt.Errorf("prepare repo for %s: %w", cfg.ID, err)
		}
		lease, err := wt.Acquire(ctx, worktree.AcquireRequest{
			BoardID:   cfg.ID,
			RepoDir:   repoDir,
			TicketKey: item.ID,
			Branch:    preferredBranch(item),
		})
		if err != nil {
			return "", false, fmt.Errorf("acquire worktree for %s/%s: %w", cfg.ID, item.ID, err)
		}
		workDir = lease.Path
		branch = lease.Branch
		_ = rt.PutWorktree(store.WorktreeState{
			ItemID:  item.ID,
			Path:    lease.Path,
			Branch:  lease.Branch,
			RepoDir: repoDir,
			Created: now,
			Updated: now,
		})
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
		Text:      sessionSnapshotText(cfg, item, workDir, branch, instruction, prevSummary, now),
		Directory: workDir,
		Ask:       true,
		Tools:     tools,
		Own:       b.workerTools(cfg.ID, agentID),
		Agent:     agentID,
	})
	if err != nil {
		cancel()
		return "", false, err
	}

	b.trackSession(sid)
	_ = rt.PutSession(store.AgentSession{
		SessionID:    sid,
		ItemID:       item.ID,
		AgentID:      agentID,
		LastActive:   now,
		WorktreePath: workDir,
		Branch:       branch,
		Active:       true,
	})

	b.wg.Add(1)
	go b.awaitSession(cancel, rt, item.ID, agentID, sid, result)
	return sid, false, nil
}

func (b *engine) awaitSession(cancel context.CancelFunc, rt *store.RuntimeStore, itemID, agentID, sid string, result <-chan session.ScheduledResult) {
	defer b.wg.Done()
	defer cancel()
	r := <-result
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
}

func (b *engine) cleanupTerminalWorktrees(ctx context.Context, cfg store.BoardConfig, rt *store.RuntimeStore) {
	if b.svc.Worktrees() == nil {
		return
	}
	snap := rt.Snapshot()
	if len(snap.Worktrees) == 0 {
		return
	}
	terminal := make(map[string]bool, len(snap.Lanes))
	for _, l := range snap.Lanes {
		if l.Terminal {
			terminal[l.ID] = true
		}
	}
	itemLane := make(map[string]string, len(snap.Items))
	for _, it := range snap.Items {
		itemLane[it.ID] = it.LaneID
	}
	for itemID := range snap.Worktrees {
		if !terminal[itemLane[itemID]] || hasActiveSession(snap.Sessions, itemID) {
			continue
		}
		if _, err := b.svc.CleanupWorktree(ctx, cfg.ID, itemID, false); err != nil {
			b.report("cleanup worktree %s/%s: %v", cfg.ID, itemID, err)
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
	if !cfg.Source.IsRemote() || strings.TrimSpace(cfg.Repo) == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	switch cfg.Source {
	case store.SourceGitHub:
		if base == "" || base == accounts.DefaultGitHubBaseURL {
			base = "https://github.com"
		}
	case store.SourceGitLab:
		if base == "" {
			base = accounts.DefaultGitLabBaseURL
		}
	}
	return base + "/" + strings.TrimLeft(strings.TrimSpace(cfg.Repo), "/") + ".git"
}
