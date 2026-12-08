package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"ouroboros/internal/safefile"
)

const (
	// DefaultWarmWindow is the default prompt-cache reuse window for board
	// agent sessions (~30 minutes).
	DefaultWarmWindow = 30 * time.Minute

	// DefaultMaxSeenEvents bounds RuntimeState.SeenEvents deduplication history.
	DefaultMaxSeenEvents = 4096
)

// ConfigStore persists board definitions atomically at <rootDir>/boards/boards.json.
type ConfigStore struct {
	mu   sync.Mutex
	path string
}

// NewConfigStore returns a ConfigStore rooted at rootDir.
func NewConfigStore(rootDir string) *ConfigStore {
	return &ConfigStore{
		path: filepath.Join(rootDir, "boards", "boards.json"),
	}
}

// Path returns the filesystem path to boards.json.
func (s *ConfigStore) Path() string {
	return s.path
}

// Load reads all configured boards from disk. A missing file returns an empty
// slice and no error.
func (s *ConfigStore) Load() ([]BoardConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *ConfigStore) loadLocked() ([]BoardConfig, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var configs []BoardConfig
	if err := json.Unmarshal(b, &configs); err != nil {
		return nil, fmt.Errorf("read board configs %s: %w", s.path, err)
	}
	return configs, nil
}

// Save validates and atomically writes configs to boards.json.
func (s *ConfigStore) Save(configs []BoardConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(configs)
}

func (s *ConfigStore) saveLocked(configs []BoardConfig) error {
	seen := make(map[string]struct{}, len(configs))
	cleaned := make([]BoardConfig, len(configs))
	for i, cfg := range configs {
		if err := cfg.Validate(); err != nil {
			return err
		}
		if _, dup := seen[cfg.ID]; dup {
			return fmt.Errorf("%w: duplicate board id %q", ErrInvalidConfig, cfg.ID)
		}
		seen[cfg.ID] = struct{}{}
		cleaned[i] = cfg.Clone()
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	out, _ := json.MarshalIndent(cleaned, "", "  ")
	return safefile.Write(s.path, append(out, '\n'), 0o600)
}

// Get returns the BoardConfig with the given boardID.
func (s *ConfigStore) Get(boardID string) (BoardConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	configs, err := s.loadLocked()
	if err != nil {
		return BoardConfig{}, err
	}
	for _, cfg := range configs {
		if cfg.ID == boardID {
			return cfg.Clone(), nil
		}
	}
	return BoardConfig{}, fmt.Errorf("%w: %s", ErrBoardNotFound, boardID)
}

// Upsert validates cfg and inserts or replaces it in boards.json.
func (s *ConfigStore) Upsert(cfg BoardConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	configs, err := s.loadLocked()
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(configs, func(c BoardConfig) bool { return c.ID == cfg.ID })
	if idx >= 0 {
		configs[idx] = cfg.Clone()
	} else {
		configs = append(configs, cfg.Clone())
	}
	return s.saveLocked(configs)
}

// Delete removes boardID from boards.json, returning ErrBoardNotFound if absent.
func (s *ConfigStore) Delete(boardID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	configs, err := s.loadLocked()
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(configs, func(c BoardConfig) bool { return c.ID == boardID })
	if idx < 0 {
		return fmt.Errorf("%w: %s", ErrBoardNotFound, boardID)
	}
	configs = slices.Delete(configs, idx, idx+1)
	return s.saveLocked(configs)
}

// SessionKey returns the canonical RuntimeState.Sessions map key for an item
// and agent pair.
func SessionKey(itemID, agentID string) string {
	return itemID + ":" + agentID
}

// AgentSession tracks the Ouro runtime session bound to an (item, agent) pair.
type AgentSession struct {
	SessionID    string    `json:"session_id"`
	ItemID       string    `json:"item_id"`
	AgentID      string    `json:"agent_id"`
	LastActive   time.Time `json:"last_active,omitzero"`
	Summary      string    `json:"summary,omitempty"`
	WorktreePath string    `json:"worktree_path,omitempty"`
	Branch       string    `json:"branch,omitempty"`
	WorktreeNote string    `json:"worktree_note,omitempty"`
	Active       bool      `json:"active,omitempty"`
}

// IsWarm reports whether s was active within window relative to now.
func (s AgentSession) IsWarm(now time.Time, window time.Duration) bool {
	if s.LastActive.IsZero() || window <= 0 {
		return false
	}
	age := now.Sub(s.LastActive)
	return age >= 0 && age <= window
}

// WorktreeState records the git worktree associated with a board item.
type WorktreeState struct {
	ItemID           string    `json:"item_id"`
	Path             string    `json:"path"`
	Branch           string    `json:"branch"`
	RepoDir          string    `json:"repo_dir,omitempty"`
	Created          time.Time `json:"created,omitzero"`
	Updated          time.Time `json:"updated,omitzero"`
	Protected        bool      `json:"protected,omitempty"`
	ProtectionReason string    `json:"protection_reason,omitempty"`
	Orphaned         bool      `json:"orphaned,omitempty"`
}

// RuntimeState is the local Ouro runtime metadata stored per board at
// <rootDir>/boards/<boardID>/state.json, strictly separated from external
// ticket data.
type RuntimeState struct {
	BoardID    string                   `json:"board_id"`
	Cursor     SyncCursor               `json:"cursor"`
	Lanes      []Lane                   `json:"lanes,omitempty"`
	Items      []Item                   `json:"items,omitempty"`
	SeenEvents map[string]time.Time     `json:"seen_events,omitempty"`
	Sessions   map[string]AgentSession  `json:"sessions,omitempty"`
	Worktrees  map[string]WorktreeState `json:"worktrees,omitempty"`
	Updated    time.Time                `json:"updated,omitzero"`
}

func cloneRuntimeState(s RuntimeState) RuntimeState {
	out := RuntimeState{
		BoardID:    s.BoardID,
		Cursor:     s.Cursor.Clone(),
		Lanes:      slices.Clone(s.Lanes),
		SeenEvents: maps.Clone(s.SeenEvents),
		Sessions:   maps.Clone(s.Sessions),
		Worktrees:  maps.Clone(s.Worktrees),
		Updated:    s.Updated,
	}
	if s.Items != nil {
		out.Items = make([]Item, len(s.Items))
		for i, it := range s.Items {
			out.Items[i] = it.Clone()
		}
	}
	return out
}

// RuntimeStore manages atomic persistence of RuntimeState for a single board.
type RuntimeStore struct {
	mu            sync.Mutex
	path          string
	maxSeenEvents int
	state         RuntimeState
}

// OpenRuntimeStore opens or initializes the runtime store at
// <rootDir>/boards/<boardID>/state.json.
func OpenRuntimeStore(rootDir, boardID string) (*RuntimeStore, error) {
	if !ValidBoardID(boardID) {
		return nil, fmt.Errorf("%w: invalid board id %q", ErrInvalidConfig, boardID)
	}
	path := filepath.Join(rootDir, "boards", boardID, "state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	st := RuntimeState{BoardID: boardID}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(b, &st); err != nil {
			return nil, fmt.Errorf("read board runtime state %s: %w", path, err)
		}
		if st.BoardID == "" {
			st.BoardID = boardID
		}
	}
	if st.SeenEvents == nil {
		st.SeenEvents = make(map[string]time.Time)
	}
	if st.Sessions == nil {
		st.Sessions = make(map[string]AgentSession)
	}
	if st.Worktrees == nil {
		st.Worktrees = make(map[string]WorktreeState)
	}
	return &RuntimeStore{
		path:          path,
		maxSeenEvents: DefaultMaxSeenEvents,
		state:         st,
	}, nil
}

// Path returns the filesystem path to state.json.
func (s *RuntimeStore) Path() string {
	return s.path
}

// SetMaxSeenEvents sets the bounded capacity for SeenEvents deduplication.
// Non-positive values are ignored.
func (s *RuntimeStore) SetMaxSeenEvents(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxSeenEvents = n
}

// Snapshot returns a deep copy of the current RuntimeState.
func (s *RuntimeStore) Snapshot() RuntimeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneRuntimeState(s.state)
}

func (s *RuntimeStore) mutate(fn func(*RuntimeState) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneRuntimeState(s.state)
	changed, err := fn(&next)
	if err != nil || !changed {
		return err
	}
	out, _ := json.MarshalIndent(next, "", "  ")
	if err := safefile.Write(s.path, append(out, '\n'), 0o600); err != nil {
		return err
	}
	s.state = next
	return nil
}

// UpdateSync persists the latest sync cursor and, when res.Changed is true,
// refreshes the cached Lanes and Items snapshot.
func (s *RuntimeStore) UpdateSync(res SyncResult, now time.Time) error {
	return s.mutate(func(st *RuntimeState) (bool, error) {
		st.Cursor = res.Cursor.Clone()
		if res.Changed {
			st.Lanes = slices.Clone(res.Lanes)
			st.Items = make([]Item, len(res.Items))
			for i, it := range res.Items {
				st.Items[i] = it.Clone()
			}
		}
		st.Updated = now
		return true, nil
	})
}

// HasSeenEvent reports whether key is recorded in the deduplication set.
func (s *RuntimeStore) HasSeenEvent(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.state.SeenEvents[key]
	return ok
}

// MarkEventSeen records key as processed at at, evicting the oldest entries
// when SeenEvents exceeds maxSeenEvents.
func (s *RuntimeStore) MarkEventSeen(key string, at time.Time) error {
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("%w: event key is required", ErrInvalidConfig)
	}
	return s.mutate(func(st *RuntimeState) (bool, error) {
		st.SeenEvents[key] = at
		pruneSeenEvents(st.SeenEvents, s.maxSeenEvents)
		st.Updated = at
		return true, nil
	})
}

func pruneSeenEvents(seen map[string]time.Time, limit int) {
	if len(seen) <= limit {
		return
	}
	type entry struct {
		key string
		at  time.Time
	}
	entries := make([]entry, 0, len(seen))
	for k, t := range seen {
		entries = append(entries, entry{key: k, at: t})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].at.Equal(entries[j].at) {
			return entries[i].key < entries[j].key
		}
		return entries[i].at.Before(entries[j].at)
	})
	drop := len(seen) - limit
	for i := 0; i < drop; i++ {
		delete(seen, entries[i].key)
	}
}

// Session returns the AgentSession for (itemID, agentID), if present.
func (s *RuntimeStore) Session(itemID, agentID string) (AgentSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.state.Sessions[SessionKey(itemID, agentID)]
	return sess, ok
}

// PutSession inserts or updates an AgentSession keyed by itemID:agentID.
func (s *RuntimeStore) PutSession(sess AgentSession) error {
	if strings.TrimSpace(sess.ItemID) == "" || strings.TrimSpace(sess.AgentID) == "" {
		return fmt.Errorf("%w: session requires item_id and agent_id", ErrInvalidConfig)
	}
	return s.mutate(func(st *RuntimeState) (bool, error) {
		st.Sessions[SessionKey(sess.ItemID, sess.AgentID)] = sess
		if !sess.LastActive.IsZero() {
			st.Updated = sess.LastActive
		}
		return true, nil
	})
}

// DeleteSession removes the AgentSession for (itemID, agentID) if present.
func (s *RuntimeStore) DeleteSession(itemID, agentID string) error {
	key := SessionKey(itemID, agentID)
	return s.mutate(func(st *RuntimeState) (bool, error) {
		if _, ok := st.Sessions[key]; !ok {
			return false, nil
		}
		delete(st.Sessions, key)
		return true, nil
	})
}

// Worktree returns the WorktreeState for itemID, if present.
func (s *RuntimeStore) Worktree(itemID string) (WorktreeState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wt, ok := s.state.Worktrees[itemID]
	return wt, ok
}

// PutWorktree inserts or updates the WorktreeState for wt.ItemID.
func (s *RuntimeStore) PutWorktree(wt WorktreeState) error {
	if strings.TrimSpace(wt.ItemID) == "" {
		return fmt.Errorf("%w: worktree requires item_id", ErrInvalidConfig)
	}
	return s.mutate(func(st *RuntimeState) (bool, error) {
		st.Worktrees[wt.ItemID] = wt
		if !wt.Updated.IsZero() {
			st.Updated = wt.Updated
		}
		return true, nil
	})
}

// DeleteWorktree removes the WorktreeState for itemID if present.
func (s *RuntimeStore) DeleteWorktree(itemID string) error {
	return s.mutate(func(st *RuntimeState) (bool, error) {
		if _, ok := st.Worktrees[itemID]; !ok {
			return false, nil
		}
		delete(st.Worktrees, itemID)
		return true, nil
	})
}
