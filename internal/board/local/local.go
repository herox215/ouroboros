// Package local implements the local JSON-backed board.Backend adapter.
package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ouroboros/internal/board"
	"ouroboros/internal/safefile"
)

const snapshotCursorKey = "local_snapshot"

// Register registers the local JSON board provider factory for board.SourceLocal.
func Register(reg *board.Registry, dataDir string) error {
	if reg == nil {
		return fmt.Errorf("%w: registry is required", board.ErrInvalidConfig)
	}
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("%w: data dir is required", board.ErrInvalidConfig)
	}
	return reg.Register(board.SourceLocal, func(cfg board.BoardConfig) (board.Backend, error) {
		return New(dataDir, cfg.ID)
	})
}

type storeData struct {
	Revision int          `json:"revision"`
	NextID   int          `json:"next_id"`
	NextCmt  int          `json:"next_comment_id,omitempty"`
	Lanes    []board.Lane `json:"lanes"`
	Items    []board.Item `json:"items"`
}

type syncSnapshot struct {
	Items map[string]itemSnap `json:"items"`
}

type itemSnap struct {
	LaneID   string   `json:"lane_id"`
	Comments []string `json:"comments,omitempty"`
}

// Backend implements board.Backend backed by an atomic JSON file at
// <dataDir>/boards/<boardID>/board.json.
type Backend struct {
	mu      sync.Mutex
	boardID string
	path    string
	now     func() time.Time
}

// New constructs a local JSON board Backend for boardID rooted at dataDir.
func New(dataDir, boardID string) (*Backend, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("%w: data dir is required", board.ErrInvalidConfig)
	}
	if !board.ValidBoardID(boardID) {
		return nil, fmt.Errorf("%w: invalid board id %q", board.ErrInvalidConfig, boardID)
	}
	return &Backend{
		boardID: boardID,
		path:    filepath.Join(dataDir, "boards", boardID, "board.json"),
		now:     time.Now,
	}, nil
}

// Path returns the filesystem path of the backing board.json file.
func (b *Backend) Path() string {
	return b.path
}

// Lanes returns the current ordered lanes for the board.
func (b *Backend) Lanes() ([]board.Lane, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, _, err := b.loadLocked()
	if err != nil {
		return nil, err
	}
	return slices.Clone(st.Lanes), nil
}

// SetLanes replaces the board's dynamic lane configuration (supporting add,
// rename, reorder, and removal of empty lanes).
func (b *Backend) SetLanes(lanes []board.Lane) error {
	if len(lanes) == 0 {
		return fmt.Errorf("%w: at least one lane is required", board.ErrInvalidConfig)
	}
	seen := make(map[string]struct{}, len(lanes))
	cleaned := make([]board.Lane, len(lanes))
	for i, l := range lanes {
		id := strings.TrimSpace(l.ID)
		if id == "" {
			return fmt.Errorf("%w: lane id is required", board.ErrInvalidConfig)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%w: duplicate lane id %q", board.ErrInvalidConfig, id)
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(l.Name)
		if name == "" {
			name = id
		}
		cleaned[i] = board.Lane{
			ID:       id,
			Name:     name,
			Terminal: l.Terminal,
			Order:    i,
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	st, _, err := b.loadLocked()
	if err != nil {
		return err
	}
	for _, it := range st.Items {
		if _, ok := seen[it.LaneID]; !ok {
			return fmt.Errorf("%w: cannot remove lane %q while item %q is in it", board.ErrInvalidConfig, it.LaneID, it.ID)
		}
	}
	st.Lanes = cleaned
	st.Revision++
	return b.saveLocked(st)
}

// ImportLegacy imports lanes, items, and NextID from a migrated legacy board.json.
func (b *Backend) ImportLegacy(data *board.LegacyData) error {
	if data == nil {
		return fmt.Errorf("%w: legacy data is required", board.ErrInvalidConfig)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	st, _, err := b.loadLocked()
	if err != nil {
		return err
	}

	lanes := slices.Clone(data.Lanes)
	if len(lanes) == 0 {
		lanes = board.DefaultLocalLanes()
	}
	items := make([]board.Item, len(data.Items))
	for i, it := range data.Items {
		c := it.Clone()
		c.BoardID = b.boardID
		items[i] = c
	}

	st.Lanes = lanes
	st.Items = items
	st.NextID = max(data.NextID, nextNumericID(items))
	st.NextCmt = max(st.NextCmt, nextCommentCounter(items))
	st.Revision++
	return b.saveLocked(st)
}

// Sync reads the local JSON board file, detects changes since cursor, and emits
// normalized BoardEvents for newly created items, lane transitions, and comments.
func (b *Backend) Sync(ctx context.Context, cursor board.SyncCursor) (board.SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return board.SyncResult{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	st, raw, err := b.loadLocked()
	if err != nil {
		return board.SyncResult{}, err
	}

	etag := computeETag(st.Revision, raw)
	if cursor.ETag != "" && cursor.ETag == etag {
		return board.SyncResult{
			Cursor:  cursor.Clone(),
			Changed: false,
		}, nil
	}

	var events []board.BoardEvent
	if prev, ok := decodeSnapshot(cursor.Extra); ok {
		events = diffEvents(b.boardID, etag, prev, st.Items)
	}

	nextCursor := cursor.Clone()
	nextCursor.ETag = etag
	nextCursor.Since = b.now().UTC()
	if nextCursor.Extra == nil {
		nextCursor.Extra = make(map[string]string)
	}
	nextCursor.Extra[snapshotCursorKey] = encodeSnapshot(st.Items)

	items := make([]board.Item, len(st.Items))
	for i, it := range st.Items {
		items[i] = it.Clone()
	}

	return board.SyncResult{
		Lanes:   slices.Clone(st.Lanes),
		Items:   items,
		Events:  events,
		Cursor:  nextCursor,
		Changed: true,
	}, nil
}

// Create creates a new ticket on the local board.
func (b *Backend) Create(ctx context.Context, actor board.Actor, in board.CreateInput) (board.Item, error) {
	if err := ctx.Err(); err != nil {
		return board.Item{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return board.Item{}, fmt.Errorf("%w: title is required", board.ErrInvalidConfig)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	st, _, err := b.loadLocked()
	if err != nil {
		return board.Item{}, err
	}

	laneID := strings.TrimSpace(in.LaneID)
	if laneID == "" {
		laneID = st.Lanes[0].ID
	} else if !hasLane(st.Lanes, laneID) {
		return board.Item{}, fmt.Errorf("%w: unknown lane %q", board.ErrInvalidConfig, laneID)
	}

	id := strconv.Itoa(st.NextID)
	st.NextID++
	now := b.now().UTC()
	item := board.Item{
		ID:      id,
		Key:     fmt.Sprintf("%s#%s", b.boardID, id),
		BoardID: b.boardID,
		Title:   title,
		Body:    in.Body,
		LaneID:  laneID,
		Author:  actorAuthor(actor),
		Labels:  slices.Clone(in.Labels),
		Created: now,
		Updated: now,
	}
	st.Items = append(st.Items, item)
	st.Revision++
	if err := b.saveLocked(st); err != nil {
		return board.Item{}, err
	}
	return item.Clone(), nil
}

// Edit updates title, body, and/or labels of an existing ticket.
func (b *Backend) Edit(ctx context.Context, _ board.Actor, itemID string, patch board.EditPatch) (board.Item, error) {
	if err := ctx.Err(); err != nil {
		return board.Item{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	st, _, err := b.loadLocked()
	if err != nil {
		return board.Item{}, err
	}

	idx := slices.IndexFunc(st.Items, func(it board.Item) bool { return it.ID == itemID })
	if idx < 0 {
		return board.Item{}, fmt.Errorf("%w: %s", board.ErrItemNotFound, itemID)
	}

	it := st.Items[idx].Clone()
	if patch.Title != nil {
		title := strings.TrimSpace(*patch.Title)
		if title == "" {
			return board.Item{}, fmt.Errorf("%w: title is required", board.ErrInvalidConfig)
		}
		it.Title = title
	}
	if patch.Body != nil {
		it.Body = *patch.Body
	}
	if patch.Labels != nil {
		it.Labels = slices.Clone(*patch.Labels)
	}
	it.Updated = b.now().UTC()
	st.Items[idx] = it
	st.Revision++
	if err := b.saveLocked(st); err != nil {
		return board.Item{}, err
	}
	return it.Clone(), nil
}

// Move moves an existing ticket to laneID.
func (b *Backend) Move(ctx context.Context, _ board.Actor, itemID, laneID string) (board.Item, error) {
	if err := ctx.Err(); err != nil {
		return board.Item{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	st, _, err := b.loadLocked()
	if err != nil {
		return board.Item{}, err
	}

	laneID = strings.TrimSpace(laneID)
	if !hasLane(st.Lanes, laneID) {
		return board.Item{}, fmt.Errorf("%w: unknown lane %q", board.ErrInvalidConfig, laneID)
	}

	idx := slices.IndexFunc(st.Items, func(it board.Item) bool { return it.ID == itemID })
	if idx < 0 {
		return board.Item{}, fmt.Errorf("%w: %s", board.ErrItemNotFound, itemID)
	}

	if st.Items[idx].LaneID == laneID {
		return st.Items[idx].Clone(), nil
	}
	st.Items[idx].LaneID = laneID
	st.Items[idx].Updated = b.now().UTC()
	st.Revision++
	if err := b.saveLocked(st); err != nil {
		return board.Item{}, err
	}
	return st.Items[idx].Clone(), nil
}

// Comment appends a new comment to an existing ticket.
func (b *Backend) Comment(ctx context.Context, actor board.Actor, itemID, body string) (board.ItemComment, error) {
	if err := ctx.Err(); err != nil {
		return board.ItemComment{}, err
	}
	if strings.TrimSpace(body) == "" {
		return board.ItemComment{}, fmt.Errorf("%w: comment body is required", board.ErrInvalidConfig)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	st, _, err := b.loadLocked()
	if err != nil {
		return board.ItemComment{}, err
	}

	idx := slices.IndexFunc(st.Items, func(it board.Item) bool { return it.ID == itemID })
	if idx < 0 {
		return board.ItemComment{}, fmt.Errorf("%w: %s", board.ErrItemNotFound, itemID)
	}

	now := b.now().UTC()
	cmt := board.ItemComment{
		ID:       fmt.Sprintf("c-%d", st.NextCmt),
		Author:   actorAuthor(actor),
		AuthorID: actor.UserID,
		Body:     body,
		Created:  now,
		Updated:  now,
	}
	st.NextCmt++
	st.Items[idx].Comments = append(st.Items[idx].Comments, cmt)
	st.Items[idx].Updated = now
	st.Revision++
	if err := b.saveLocked(st); err != nil {
		return board.ItemComment{}, err
	}
	return cmt, nil
}

func (b *Backend) loadLocked() (storeData, []byte, error) {
	raw, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return storeData{
			NextID:  1,
			NextCmt: 1,
			Lanes:   board.DefaultLocalLanes(),
		}, nil, nil
	}
	if err != nil {
		return storeData{}, nil, err
	}

	var st storeData
	if err := json.Unmarshal(raw, &st); err != nil {
		return storeData{}, nil, fmt.Errorf("read local board %s: %w", b.path, err)
	}
	if len(st.Lanes) == 0 {
		st.Lanes = board.DefaultLocalLanes()
	}
	if minNext := nextNumericID(st.Items); st.NextID < minNext {
		st.NextID = minNext
	}
	if minCmt := nextCommentCounter(st.Items); st.NextCmt < minCmt {
		st.NextCmt = minCmt
	}
	for i := range st.Items {
		if st.Items[i].BoardID == "" {
			st.Items[i].BoardID = b.boardID
		}
	}
	return st, raw, nil
}

func (b *Backend) saveLocked(st storeData) error {
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return err
	}
	out, _ := json.MarshalIndent(st, "", "  ")
	return safefile.Write(b.path, append(out, '\n'), 0o600)
}

func hasLane(lanes []board.Lane, laneID string) bool {
	return slices.ContainsFunc(lanes, func(l board.Lane) bool { return l.ID == laneID })
}

func actorAuthor(actor board.Actor) string {
	if s := strings.TrimSpace(actor.Handle); s != "" {
		return s
	}
	if s := strings.TrimSpace(actor.AgentID); s != "" {
		return s
	}
	return strings.TrimSpace(actor.UserID)
}

func nextNumericID(items []board.Item) int {
	next := 1
	for _, it := range items {
		if n, err := strconv.Atoi(it.ID); err == nil && n >= next {
			next = n + 1
		}
	}
	return next
}

func nextCommentCounter(items []board.Item) int {
	next := 1
	for _, it := range items {
		for _, c := range it.Comments {
			if rest, ok := strings.CutPrefix(c.ID, "c-"); ok {
				if n, err := strconv.Atoi(rest); err == nil && n >= next {
					next = n + 1
				}
			}
		}
	}
	return next
}

func computeETag(rev int, raw []byte) string {
	if len(raw) == 0 {
		return "empty"
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("rev:%d:%s", rev, hex.EncodeToString(sum[:8]))
}

func encodeSnapshot(items []board.Item) string {
	snap := syncSnapshot{
		Items: make(map[string]itemSnap, len(items)),
	}
	for _, it := range items {
		cIDs := make([]string, len(it.Comments))
		for i, c := range it.Comments {
			cIDs[i] = c.ID
		}
		snap.Items[it.ID] = itemSnap{
			LaneID:   it.LaneID,
			Comments: cIDs,
		}
	}
	b, _ := json.Marshal(snap)
	return string(b)
}

func decodeSnapshot(extra map[string]string) (syncSnapshot, bool) {
	raw, ok := extra[snapshotCursorKey]
	if !ok || raw == "" {
		return syncSnapshot{}, false
	}
	var snap syncSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return syncSnapshot{}, false
	}
	if snap.Items == nil {
		snap.Items = make(map[string]itemSnap)
	}
	return snap, true
}

func diffEvents(boardID, rev string, prev syncSnapshot, items []board.Item) []board.BoardEvent {
	var events []board.BoardEvent
	for _, it := range items {
		old, existed := prev.Items[it.ID]
		if !existed {
			events = append(events, board.BoardEvent{
				Kind:     board.EventItemCreated,
				BoardID:  boardID,
				ItemID:   it.ID,
				LaneID:   it.LaneID,
				Author:   it.Author,
				Text:     it.Title,
				At:       it.Created,
				Revision: rev,
			})
			for _, c := range it.Comments {
				events = append(events, commentEvent(boardID, rev, it, c))
			}
			continue
		}
		if old.LaneID != it.LaneID {
			events = append(events, board.BoardEvent{
				Kind:       board.EventLaneEnter,
				BoardID:    boardID,
				ItemID:     it.ID,
				LaneID:     it.LaneID,
				FromLaneID: old.LaneID,
				Author:     it.Author,
				Text:       it.Title,
				At:         it.Updated,
				Revision:   rev,
			})
		}
		seen := make(map[string]struct{}, len(old.Comments))
		for _, id := range old.Comments {
			seen[id] = struct{}{}
		}
		for _, c := range it.Comments {
			if _, ok := seen[c.ID]; !ok {
				events = append(events, commentEvent(boardID, rev, it, c))
			}
		}
	}
	return events
}

func commentEvent(boardID, rev string, it board.Item, c board.ItemComment) board.BoardEvent {
	return board.BoardEvent{
		Kind:      board.EventComment,
		BoardID:   boardID,
		ItemID:    it.ID,
		LaneID:    it.LaneID,
		CommentID: c.ID,
		Author:    c.Author,
		AuthorID:  c.AuthorID,
		Text:      c.Body,
		At:        c.Created,
		Revision:  rev,
	}
}
