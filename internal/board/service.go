package board

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/agents"
	"ouroboros/internal/gitauth"
	"ouroboros/internal/worktree"
)

// ErrReviewUnsupported is returned when a code review operation is invoked on a
// board backend that does not implement ReviewBackend (such as local or markdown).
var ErrReviewUnsupported = errors.New("board does not support code reviews")

// legacyImporter is implemented by local.Backend to avoid a circular package
// dependency between internal/board and internal/board/local.
type legacyImporter interface {
	ImportLegacy(data *LegacyData) error
}

// ServiceOptions configures a Single-Source-of-Truth board.Service.
type ServiceOptions struct {
	DataDir         string
	LegacyBoardPath string
	Registry        *Registry
	Accounts        *accounts.Store
	Agents          *agents.Store
	Worktrees       *worktree.Manager
	ProfileName     func() string
	Now             func() time.Time
}

// BoardView is the unified read snapshot of a single board returned by GetBoard.
type BoardView struct {
	Config    BoardConfig              `json:"config"`
	Lanes     []Lane                   `json:"lanes"`
	Items     []Item                   `json:"items"`
	Worktrees map[string]WorktreeState `json:"worktrees,omitempty"`
	Sessions  map[string]AgentSession  `json:"sessions,omitempty"`
	LastSync  time.Time                `json:"last_sync,omitzero"`
}

// Service is the Single Source of Truth for all Multi-Board v2 operations:
// board configuration, synchronization, static per-agent authorization,
// ticket/review mutations, trigger rules, forge accounts, and git worktrees.
type Service struct {
	dataDir     string
	configs     *ConfigStore
	registry    *Registry
	accounts    *accounts.Store
	agents      *agents.Store
	worktrees   *worktree.Manager
	profileName func() string
	now         func() time.Time

	mu       sync.Mutex
	backends map[string]Backend
	runtimes map[string]*RuntimeStore
	syncHook func(context.Context, BoardConfig, SyncResult)
}

// SetSyncHook registers an optional callback invoked after every successful
// SyncBoard call so orchestrators can dispatch trigger rules and @mentions
// even when a sync is initiated manually (e.g. from the Web UI).
func (s *Service) SetSyncHook(fn func(context.Context, BoardConfig, SyncResult)) {
	s.mu.Lock()
	s.syncHook = fn
	s.mu.Unlock()
}

// NewService constructs a Service, running one-time auto-migration from
// LegacyBoardPath when boards.json is empty and the legacy board.json exists.
func NewService(opts ServiceOptions) (*Service, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return nil, fmt.Errorf("%w: data dir is required", ErrInvalidConfig)
	}
	if opts.Registry == nil {
		return nil, fmt.Errorf("%w: provider registry is required", ErrInvalidConfig)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	profileFn := opts.ProfileName
	if profileFn == nil {
		profileFn = func() string { return "" }
	}
	s := &Service{
		dataDir:     opts.DataDir,
		configs:     NewConfigStore(opts.DataDir),
		registry:    opts.Registry,
		accounts:    opts.Accounts,
		agents:      opts.Agents,
		worktrees:   opts.Worktrees,
		profileName: profileFn,
		now:         nowFn,
		backends:    make(map[string]Backend),
		runtimes:    make(map[string]*RuntimeStore),
	}
	if p := strings.TrimSpace(opts.LegacyBoardPath); p != "" {
		if _, statErr := os.Stat(p); statErr == nil {
			migrated, data, err := MigrateLegacy(p, s.configs, s.now().UTC())
			if err != nil {
				return nil, fmt.Errorf("migrate legacy board: %w", err)
			}
			if migrated && data != nil {
				backend, err := s.backendFor(data.Board)
				if err != nil {
					return nil, fmt.Errorf("init migrated board backend: %w", err)
				}
				if imp, ok := backend.(legacyImporter); ok {
					if err := imp.ImportLegacy(data); err != nil {
						return nil, fmt.Errorf("import legacy tickets: %w", err)
					}
				}
				rt, err := s.Runtime(data.Board.ID)
				if err != nil {
					return nil, err
				}
				res := SyncResult{
					Lanes:   data.Lanes,
					Items:   data.Items,
					Changed: true,
				}
				if err := rt.UpdateSync(res, s.now().UTC()); err != nil {
					return nil, err
				}
			}
		}
	}
	return s, nil
}

// Worktrees returns the configured worktree.Manager (may be nil).
func (s *Service) Worktrees() *worktree.Manager {
	return s.worktrees
}

// ProfileName returns the current profile display name.
func (s *Service) ProfileName() string {
	return s.profileName()
}

// AgentsList returns all configured agents (falling back to the default thread
// agent when no agents.Store is attached).
func (s *Service) AgentsList() ([]agents.Agent, error) {
	if s.agents == nil {
		return []agents.Agent{{ID: agents.Thread, Kind: agents.Thread, Name: s.profileName()}}, nil
	}
	return s.agents.List(s.profileName())
}

// Runtime returns (opening and caching if needed) the RuntimeStore for boardID.
func (s *Service) Runtime(boardID string) (*RuntimeStore, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtimes[boardID]; ok {
		return rt, nil
	}
	rt, err := OpenRuntimeStore(s.dataDir, boardID)
	if err != nil {
		return nil, err
	}
	s.runtimes[boardID] = rt
	return rt, nil
}

func (s *Service) backendFor(cfg BoardConfig) (Backend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.backends[cfg.ID]; ok {
		return b, nil
	}
	b, err := s.registry.Build(cfg)
	if err != nil {
		return nil, err
	}
	s.backends[cfg.ID] = b
	return b, nil
}

// ListBoards returns all configured boards.
func (s *Service) ListBoards() ([]BoardConfig, error) {
	return s.configs.Load()
}

// GetBoard returns the unified BoardView (config, cached lanes/items,
// worktrees, sessions, and last sync timestamp) for boardID.
func (s *Service) GetBoard(boardID string) (BoardView, error) {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return BoardView{}, err
	}
	rt, err := s.Runtime(boardID)
	if err != nil {
		return BoardView{}, err
	}
	snap := rt.Snapshot()
	return BoardView{
		Config:    cfg,
		Lanes:     snap.Lanes,
		Items:     snap.Items,
		Worktrees: snap.Worktrees,
		Sessions:  snap.Sessions,
		LastSync:  snap.Updated,
	}, nil
}

// SaveBoard validates cfg, verifies remote read account and rule agent
// authorizations, persists cfg to boards.json, and resets any cached backend.
func (s *Service) SaveBoard(cfg BoardConfig) (BoardConfig, error) {
	if err := cfg.Validate(); err != nil {
		return BoardConfig{}, err
	}
	if err := s.validateLocalPaths(cfg); err != nil {
		return BoardConfig{}, err
	}
	if !s.registry.Has(cfg.Source) {
		return BoardConfig{}, fmt.Errorf("%w: %q", ErrUnknownSource, cfg.Source)
	}
	if cfg.Source.IsRemote() {
		if err := s.validateReadAccount(cfg); err != nil {
			return BoardConfig{}, err
		}
	}
	for _, r := range cfg.Rules {
		if err := s.validateRuleAgent(cfg, r.AgentID); err != nil {
			return BoardConfig{}, err
		}
	}
	if err := s.configs.Upsert(cfg); err != nil {
		return BoardConfig{}, err
	}
	s.mu.Lock()
	delete(s.backends, cfg.ID)
	s.mu.Unlock()
	return cfg.Clone(), nil
}

func (s *Service) validateLocalPaths(cfg BoardConfig) error {
	if s.dataDir == "" {
		return nil
	}
	dataRoot := resolveBoardPath(s.dataDir)
	managedBoards := filepath.Join(dataRoot, "boards")
	if p := strings.TrimSpace(cfg.Path); p != "" {
		target := resolveBoardPath(p)
		if pathWithin(target, dataRoot) && !pathWithin(target, managedBoards) {
			return fmt.Errorf("%w: path %q must not point into node data directory", ErrInvalidConfig, p)
		}
	}
	if ws := strings.TrimSpace(cfg.Workspace); ws != "" {
		target := resolveBoardPath(ws)
		if target == dataRoot {
			return fmt.Errorf("%w: workspace %q must not point to node data directory", ErrInvalidConfig, ws)
		}
		for _, sensitive := range []string{"credentials.json", "config.json", "history", "gateways"} {
			if pathWithin(target, filepath.Join(dataRoot, sensitive)) {
				return fmt.Errorf("%w: workspace %q must not point to node state %q", ErrInvalidConfig, ws, sensitive)
			}
		}
	}
	return nil
}

func resolveBoardPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	// If the leaf does not exist yet, resolve its parent directory.
	dir := filepath.Dir(abs)
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(filepath.Join(realDir, filepath.Base(abs)))
	}
	return filepath.Clean(abs)
}

func pathWithin(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s *Service) validateReadAccount(cfg BoardConfig) error {
	if s.accounts == nil {
		return fmt.Errorf("%w: account store is not configured", accounts.ErrUnauthorized)
	}
	readID := strings.TrimSpace(cfg.ReadAccount)
	if readID == "" {
		return fmt.Errorf("%w: remote board requires read_account", ErrInvalidConfig)
	}
	acc, err := s.accounts.Get(readID)
	if err != nil {
		return fmt.Errorf("%w: read_account %q: %v", ErrInvalidConfig, readID, err)
	}
	normBase, err := accounts.NormalizeBaseURL(string(cfg.Source), cfg.BaseURL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if acc.Platform != string(cfg.Source) || acc.BaseURL != normBase {
		return fmt.Errorf("%w: read_account %q does not match %s (%s)", ErrInvalidConfig, readID, cfg.Source, normBase)
	}
	return nil
}

// DeleteBoard removes boardID from boards.json and evicts its cached handles.
func (s *Service) DeleteBoard(boardID string) error {
	if err := s.configs.Delete(boardID); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.backends, boardID)
	delete(s.runtimes, boardID)
	s.mu.Unlock()
	return nil
}

// SyncBoard runs an incremental sync against the board's Backend, updates its
// RuntimeStore, and returns the SyncResult including any new BoardEvents.
func (s *Service) SyncBoard(ctx context.Context, boardID string) (SyncResult, error) {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return SyncResult{}, err
	}
	backend, err := s.backendFor(cfg)
	if err != nil {
		return SyncResult{}, err
	}
	rt, err := s.Runtime(boardID)
	if err != nil {
		return SyncResult{}, err
	}
	snap := rt.Snapshot()
	res, err := backend.Sync(ctx, snap.Cursor)
	if err != nil {
		return SyncResult{}, err
	}
	if err := rt.UpdateSync(res, s.now().UTC()); err != nil {
		return SyncResult{}, err
	}
	s.mu.Lock()
	hook := s.syncHook
	s.mu.Unlock()
	if hook != nil {
		hook(ctx, cfg, res)
	}
	return res, nil
}

// ReadGitAuth resolves the Git authentication credentials for boardID's
// read_account (used for clone and fetch of the base checkout). Non-remote
// boards return (nil, nil). Remote boards fail closed when read_account or its
// token is missing, mismatched, or invalid.
func (s *Service) ReadGitAuth(boardID string) (*gitauth.Credentials, error) {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return nil, err
	}
	if !cfg.Source.IsRemote() {
		return nil, nil
	}
	acc, err := s.resolveReadAccount(cfg)
	if err != nil {
		return nil, err
	}
	tok, err := s.accounts.Token(acc.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: read_account %q on %s (%s): %v",
			gitauth.ErrMissingAccount, acc.ID, cfg.Source, gitauth.GitBaseURL(string(cfg.Source), cfg.BaseURL), err)
	}
	return gitauth.New(acc, tok)
}

// ActorGitAuth resolves the Git authentication credentials for agentID acting
// on boardID (used for git push and remote operations inside work sessions).
// Non-remote boards return (nil, nil) after validating agent authorization.
// Remote boards enforce AuthorizeActor and fail closed when the agent has no
// matching forge account.
func (s *Service) ActorGitAuth(boardID, agentID string) (*gitauth.Credentials, error) {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return nil, err
	}
	if !cfg.Source.IsRemote() {
		_, err := s.authorizeForConfig(cfg, agentID)
		return nil, err
	}
	acc, tok, err := s.authorizeRemote(cfg, agentID)
	if err != nil {
		return nil, err
	}
	return gitauth.New(acc, tok)
}

func (s *Service) resolveReadAccount(cfg BoardConfig) (accounts.Account, error) {
	if s.accounts == nil {
		return accounts.Account{}, fmt.Errorf("%w: account store is not configured (board=%s, base_url=%s)",
			gitauth.ErrMissingAccount, cfg.ID, gitauth.GitBaseURL(string(cfg.Source), cfg.BaseURL))
	}
	readID := strings.TrimSpace(cfg.ReadAccount)
	if readID == "" {
		return accounts.Account{}, fmt.Errorf("%w: board %s has no read_account configured (base_url=%s)",
			gitauth.ErrMissingAccount, cfg.ID, gitauth.GitBaseURL(string(cfg.Source), cfg.BaseURL))
	}
	acc, err := s.accounts.Get(readID)
	if err != nil {
		return accounts.Account{}, fmt.Errorf("%w: read_account %q on %s (%s): %v",
			gitauth.ErrMissingAccount, readID, cfg.Source, gitauth.GitBaseURL(string(cfg.Source), cfg.BaseURL), err)
	}
	normBase, err := accounts.NormalizeBaseURL(string(cfg.Source), cfg.BaseURL)
	if err != nil {
		return accounts.Account{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if acc.Platform != string(cfg.Source) || acc.BaseURL != normBase {
		return accounts.Account{}, fmt.Errorf("%w: read_account %q does not match %s (%s)",
			gitauth.ErrMissingAccount, readID, cfg.Source, normBase)
	}
	return acc, nil
}

func (s *Service) authorizeRemote(cfg BoardConfig, agentID string) (accounts.Account, string, error) {
	id := agents.Of(strings.TrimSpace(agentID))
	ag, err := s.lookupAgent(id)
	if err != nil {
		return accounts.Account{}, "", err
	}
	if s.accounts == nil {
		return accounts.Account{}, "", fmt.Errorf("%w: account store is not configured", accounts.ErrUnauthorized)
	}
	return s.accounts.Authorize(ag.Accounts, string(cfg.Source), cfg.BaseURL)
}

// AuthorizeActor resolves the Actor credentials for agentID on boardID.
// For remote boards, it enforces static per-agent authorization via
// accounts.Store.Authorize and fails closed with accounts.ErrUnauthorized.
// For local and markdown boards, it derives a deterministic @handle via
// accounts.LocalHandle.
func (s *Service) AuthorizeActor(boardID, agentID string) (Actor, BoardConfig, Backend, error) {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return Actor{}, BoardConfig{}, nil, err
	}
	backend, err := s.backendFor(cfg)
	if err != nil {
		return Actor{}, BoardConfig{}, nil, err
	}
	actor, err := s.authorizeForConfig(cfg, agentID)
	if err != nil {
		return Actor{}, BoardConfig{}, nil, err
	}
	return actor, cfg, backend, nil
}

func (s *Service) authorizeForConfig(cfg BoardConfig, agentID string) (Actor, error) {
	if cfg.Source.IsRemote() {
		acc, tok, err := s.authorizeRemote(cfg, agentID)
		if err != nil {
			return Actor{}, err
		}
		return Actor{
			AgentID:   agents.Of(strings.TrimSpace(agentID)),
			Handle:    "@" + acc.Username,
			AccountID: acc.ID,
			UserID:    acc.UserID,
			Token:     tok,
		}, nil
	}
	id := agents.Of(strings.TrimSpace(agentID))
	ag, err := s.lookupAgent(id)
	if err != nil {
		return Actor{}, err
	}
	display := ag.Name
	if display == "" && ag.ID == agents.Thread {
		display = s.profileName()
	}
	if display == "" {
		display = ag.ID
	}
	return Actor{
		AgentID: ag.ID,
		Handle:  accounts.LocalHandle(display),
	}, nil
}

func (s *Service) lookupAgent(id string) (agents.Agent, error) {
	if agents.Reserved(id) {
		return agents.Agent{}, fmt.Errorf("%w: system agent %q cannot act on boards", accounts.ErrUnauthorized, id)
	}
	list, err := s.AgentsList()
	if err != nil {
		return agents.Agent{}, err
	}
	for _, a := range list {
		if a.ID == id {
			return a, nil
		}
	}
	return agents.Agent{}, fmt.Errorf("%w: unknown agent %q", accounts.ErrUnauthorized, id)
}

func (s *Service) validateRuleAgent(cfg BoardConfig, agentID string) error {
	_, err := s.authorizeForConfig(cfg, agentID)
	return err
}

// GetItem returns a cached item by ID or Key from boardID's RuntimeStore.
func (s *Service) GetItem(boardID, itemID string) (Item, error) {
	if _, err := s.configs.Get(boardID); err != nil {
		return Item{}, err
	}
	rt, err := s.Runtime(boardID)
	if err != nil {
		return Item{}, err
	}
	snap := rt.Snapshot()
	for _, it := range snap.Items {
		if it.ID == itemID || it.Key == itemID {
			return it.Clone(), nil
		}
	}
	return Item{}, fmt.Errorf("%w: %s/%s", ErrItemNotFound, boardID, itemID)
}

// CreateItem creates a new item on boardID as agentID.
func (s *Service) CreateItem(ctx context.Context, boardID, agentID string, in CreateInput) (Item, error) {
	actor, _, backend, err := s.AuthorizeActor(boardID, agentID)
	if err != nil {
		return Item{}, err
	}
	item, err := backend.Create(ctx, actor, in)
	if err != nil {
		return Item{}, err
	}
	if rt, err := s.Runtime(boardID); err == nil {
		_ = s.upsertCachedItem(rt, item)
	}
	return item, nil
}

// EditItem updates an existing item on boardID as agentID.
func (s *Service) EditItem(ctx context.Context, boardID, agentID, itemID string, patch EditPatch) (Item, error) {
	actor, _, backend, err := s.AuthorizeActor(boardID, agentID)
	if err != nil {
		return Item{}, err
	}
	item, err := backend.Edit(ctx, actor, itemID, patch)
	if err != nil {
		return Item{}, err
	}
	if rt, err := s.Runtime(boardID); err == nil {
		_ = s.upsertCachedItem(rt, item)
	}
	return item, nil
}

// MoveItem moves itemID to laneID on boardID as agentID.
func (s *Service) MoveItem(ctx context.Context, boardID, agentID, itemID, laneID string) (Item, error) {
	actor, _, backend, err := s.AuthorizeActor(boardID, agentID)
	if err != nil {
		return Item{}, err
	}
	item, err := backend.Move(ctx, actor, itemID, laneID)
	if err != nil {
		return Item{}, err
	}
	if rt, err := s.Runtime(boardID); err == nil {
		_ = s.upsertCachedItem(rt, item)
	}
	return item, nil
}

// CommentItem adds a comment to itemID on boardID as agentID.
func (s *Service) CommentItem(ctx context.Context, boardID, agentID, itemID, body string) (ItemComment, error) {
	actor, _, backend, err := s.AuthorizeActor(boardID, agentID)
	if err != nil {
		return ItemComment{}, err
	}
	cmt, err := backend.Comment(ctx, actor, itemID, body)
	if err != nil {
		return ItemComment{}, err
	}
	if rt, err := s.Runtime(boardID); err == nil {
		_ = s.appendCachedComment(rt, itemID, cmt)
	}
	return cmt, nil
}

func (s *Service) upsertCachedItem(rt *RuntimeStore, item Item) error {
	now := s.now().UTC()
	return rt.mutate(func(st *RuntimeState) (bool, error) {
		idx := slices.IndexFunc(st.Items, func(it Item) bool { return it.ID == item.ID })
		if idx >= 0 {
			st.Items[idx] = item.Clone()
		} else {
			st.Items = append(st.Items, item.Clone())
		}
		st.Updated = now
		return true, nil
	})
}

func (s *Service) appendCachedComment(rt *RuntimeStore, itemID string, cmt ItemComment) error {
	now := s.now().UTC()
	return rt.mutate(func(st *RuntimeState) (bool, error) {
		idx := slices.IndexFunc(st.Items, func(it Item) bool { return it.ID == itemID || it.Key == itemID })
		if idx < 0 {
			return false, nil
		}
		st.Items[idx].Comments = append(st.Items[idx].Comments, cmt)
		st.Items[idx].Updated = now
		st.Updated = now
		return true, nil
	})
}

func (s *Service) reviewBackend(boardID, agentID string) (Actor, ReviewBackend, error) {
	actor, _, backend, err := s.AuthorizeActor(boardID, agentID)
	if err != nil {
		return Actor{}, nil, err
	}
	rb, ok := backend.(ReviewBackend)
	if !ok {
		return Actor{}, nil, fmt.Errorf("%w: %s", ErrReviewUnsupported, boardID)
	}
	return actor, rb, nil
}

// GetReviewDiff fetches the unified diff and per-file patches for reviewID.
func (s *Service) GetReviewDiff(ctx context.Context, boardID, agentID, reviewID string) (ReviewDiff, error) {
	actor, rb, err := s.reviewBackend(boardID, agentID)
	if err != nil {
		return ReviewDiff{}, err
	}
	return rb.GetReviewDiff(ctx, actor, reviewID)
}

// ListReviewComments lists review and inline comments on reviewID.
func (s *Service) ListReviewComments(ctx context.Context, boardID, agentID, reviewID string) ([]ReviewComment, error) {
	actor, rb, err := s.reviewBackend(boardID, agentID)
	if err != nil {
		return nil, err
	}
	return rb.ListReviewComments(ctx, actor, reviewID)
}

// SubmitReview submits an approval, change request, or comment review on reviewID.
func (s *Service) SubmitReview(ctx context.Context, boardID, agentID, reviewID string, in ReviewSubmission) error {
	if err := in.Validate(); err != nil {
		return err
	}
	actor, rb, err := s.reviewBackend(boardID, agentID)
	if err != nil {
		return err
	}
	return rb.SubmitReview(ctx, actor, reviewID, in)
}

// CreateReview opens a new PR/MR linked to an item on boardID.
func (s *Service) CreateReview(ctx context.Context, boardID, agentID string, in CreateReviewInput) (LinkedReview, error) {
	actor, rb, err := s.reviewBackend(boardID, agentID)
	if err != nil {
		return LinkedReview{}, err
	}
	return rb.CreateReview(ctx, actor, in)
}

// ListRules returns all configured trigger rules for boardID.
func (s *Service) ListRules(boardID string) ([]TriggerRule, error) {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return nil, err
	}
	return slices.Clone(cfg.Rules), nil
}

// SaveRule validates rule, checks that rule.AgentID exists and is authorized
// for boardID, and inserts or replaces the rule in boards.json.
func (s *Service) SaveRule(boardID string, rule TriggerRule) (TriggerRule, error) {
	if err := rule.Validate(); err != nil {
		return TriggerRule{}, err
	}
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return TriggerRule{}, err
	}
	if err := s.validateRuleAgent(cfg, rule.AgentID); err != nil {
		return TriggerRule{}, err
	}
	idx := slices.IndexFunc(cfg.Rules, func(r TriggerRule) bool { return r.ID == rule.ID })
	if idx >= 0 {
		cfg.Rules[idx] = rule
	} else {
		cfg.Rules = append(cfg.Rules, rule)
	}
	if err := s.configs.Upsert(cfg); err != nil {
		return TriggerRule{}, err
	}
	return rule, nil
}

// ToggleRule enables or disables ruleID on boardID.
func (s *Service) ToggleRule(boardID, ruleID string, enabled bool) (TriggerRule, error) {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return TriggerRule{}, err
	}
	idx := slices.IndexFunc(cfg.Rules, func(r TriggerRule) bool { return r.ID == ruleID })
	if idx < 0 {
		return TriggerRule{}, fmt.Errorf("%w: rule %q not found on board %q", ErrInvalidRule, ruleID, boardID)
	}
	cfg.Rules[idx].Enabled = enabled
	if err := s.configs.Upsert(cfg); err != nil {
		return TriggerRule{}, err
	}
	return cfg.Rules[idx], nil
}

// DeleteRule removes ruleID from boardID.
func (s *Service) DeleteRule(boardID, ruleID string) error {
	cfg, err := s.configs.Get(boardID)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(cfg.Rules, func(r TriggerRule) bool { return r.ID == ruleID })
	if idx < 0 {
		return fmt.Errorf("%w: rule %q not found on board %q", ErrInvalidRule, ruleID, boardID)
	}
	cfg.Rules = slices.Delete(cfg.Rules, idx, idx+1)
	return s.configs.Upsert(cfg)
}

// ListAccounts returns all verified forge accounts.
func (s *Service) ListAccounts() ([]accounts.Account, error) {
	if s.accounts == nil {
		return nil, errors.New("accounts store is not configured")
	}
	return s.accounts.List()
}

// AddAccount verifies and stores a new forge platform account.
func (s *Service) AddAccount(ctx context.Context, in accounts.AddInput) (accounts.Account, error) {
	if s.accounts == nil {
		return accounts.Account{}, errors.New("accounts store is not configured")
	}
	return s.accounts.Add(ctx, in)
}

// RenameAccount updates the display name of an existing forge account.
func (s *Service) RenameAccount(id, name string) (accounts.Account, error) {
	if s.accounts == nil {
		return accounts.Account{}, errors.New("accounts store is not configured")
	}
	return s.accounts.Rename(id, name)
}

// RemoveAccount deletes a forge account and removes it from all agents.
func (s *Service) RemoveAccount(id string) error {
	if s.accounts == nil {
		return errors.New("accounts store is not configured")
	}
	if err := s.accounts.Remove(id); err != nil {
		return err
	}
	if s.agents != nil {
		return s.agents.RemoveAccount(id)
	}
	return nil
}

// ListWorktrees returns managed git worktrees for boardID (or all boards if empty).
func (s *Service) ListWorktrees(boardID string) ([]worktree.Entry, error) {
	if s.worktrees == nil {
		return nil, errors.New("worktree manager is not configured")
	}
	return s.worktrees.List(boardID)
}

// CleanupWorktree removes or protects a managed worktree for (boardID, ticketKey)
// and updates the board's RuntimeStore accordingly.
func (s *Service) CleanupWorktree(ctx context.Context, boardID, ticketKey string, force bool) (worktree.CleanupResult, error) {
	if s.worktrees == nil {
		return worktree.CleanupResult{}, errors.New("worktree manager is not configured")
	}
	var rt *RuntimeStore
	var existing WorktreeState
	var hasExisting bool
	if ValidBoardID(boardID) {
		if r, err := s.Runtime(boardID); err == nil {
			rt = r
			existing, hasExisting = rt.Worktree(ticketKey)
		}
	}
	res, err := s.worktrees.Cleanup(ctx, worktree.CleanupRequest{
		BoardID:   boardID,
		RepoDir:   existing.RepoDir,
		TicketKey: ticketKey,
		Branch:    existing.Branch,
		Force:     force,
	})
	if err != nil {
		return worktree.CleanupResult{}, err
	}
	if rt != nil {
		switch {
		case res.Removed:
			_ = rt.DeleteWorktree(ticketKey)
		case res.Protected:
			wt := existing
			if !hasExisting {
				wt = WorktreeState{
					ItemID:  ticketKey,
					Path:    res.Path,
					Branch:  res.Branch,
					Created: s.now().UTC(),
				}
			}
			wt.Protected = true
			wt.ProtectionReason = res.Reason
			wt.Updated = s.now().UTC()
			_ = rt.PutWorktree(wt)
		case !res.Protected && hasExisting:
			// Worktree directory is already gone on disk; remove stale runtime record.
			_ = rt.DeleteWorktree(ticketKey)
		}
	}
	return res, nil
}
