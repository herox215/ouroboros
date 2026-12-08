// Package markdown implements the folder-per-lane Markdown board.Backend adapter.
package markdown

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
	"sort"
	"strings"
	"sync"
	"time"

	"ouroboros/internal/board"
	"ouroboros/internal/safefile"
)

const snapshotCursorKey = "markdown_snapshot"

// Register registers the folder-per-lane Markdown board provider factory for
// board.SourceMarkdown.
func Register(reg *board.Registry) error {
	if reg == nil {
		return fmt.Errorf("%w: registry is required", board.ErrInvalidConfig)
	}
	return reg.Register(board.SourceMarkdown, func(cfg board.BoardConfig) (board.Backend, error) {
		return New(cfg.ID, cfg.Path)
	})
}

type syncSnapshot struct {
	Items map[string]itemSnap `json:"items"`
}

type itemSnap struct {
	LaneID   string   `json:"lane_id"`
	Comments []string `json:"comments,omitempty"`
}

// Backend implements board.Backend on a directory where each subfolder is a
// dynamic lane containing human-readable Markdown ticket files.
type Backend struct {
	mu      sync.Mutex
	boardID string
	rootDir string
	now     func() time.Time
}

// New constructs a Markdown folder-per-lane Backend for boardID at rootDir.
func New(boardID, rootDir string) (*Backend, error) {
	if !board.ValidBoardID(boardID) {
		return nil, fmt.Errorf("%w: invalid board id %q", board.ErrInvalidConfig, boardID)
	}
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("%w: markdown board path is required", board.ErrInvalidConfig)
	}
	return &Backend{
		boardID: boardID,
		rootDir: rootDir,
		now:     time.Now,
	}, nil
}

// RootDir returns the root directory of the Markdown board.
func (b *Backend) RootDir() string {
	return b.rootDir
}

// Sync scans all lane folders, compares against the snapshot in cursor.Extra,
// and emits EventItemCreated, EventLaneEnter, and EventComment for changes.
func (b *Backend) Sync(ctx context.Context, cursor board.SyncCursor) (board.SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return board.SyncResult{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	lanes, docs, etag, err := b.scanLocked()
	if err != nil {
		return board.SyncResult{}, err
	}
	if cursor.ETag != "" && cursor.ETag == etag {
		return board.SyncResult{
			Cursor:  cursor.Clone(),
			Changed: false,
		}, nil
	}

	items := cloneItems(docs)
	var events []board.BoardEvent
	if prev, ok := decodeSnapshot(cursor.Extra); ok {
		events = diffEvents(b.boardID, etag, prev, items)
	}

	nextCursor := cursor.Clone()
	nextCursor.ETag = etag
	nextCursor.Since = b.now().UTC()
	if nextCursor.Extra == nil {
		nextCursor.Extra = make(map[string]string)
	}
	nextCursor.Extra[snapshotCursorKey] = encodeSnapshot(items)

	return board.SyncResult{
		Lanes:   lanes,
		Items:   items,
		Events:  events,
		Cursor:  nextCursor,
		Changed: true,
	}, nil
}

// Create writes a new <id>-<slug>.md ticket file in the target lane folder.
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

	lanes, docs, _, err := b.scanLocked()
	if err != nil {
		return board.Item{}, err
	}

	laneID := strings.TrimSpace(in.LaneID)
	if laneID == "" {
		if len(lanes) > 0 {
			laneID = lanes[0].ID
		} else {
			laneID = "backlog"
		}
	}
	if !validLaneName(laneID) {
		return board.Item{}, fmt.Errorf("%w: invalid lane %q", board.ErrInvalidConfig, laneID)
	}

	laneDir := filepath.Join(b.rootDir, laneID)
	if err := os.MkdirAll(laneDir, 0o755); err != nil {
		return board.Item{}, err
	}

	id := fmt.Sprintf("%d", nextNumericID(docs))
	now := b.now().UTC()
	filename := fmt.Sprintf("%s-%s.md", id, slugify(title))
	doc := ticketDoc{
		item: board.Item{
			ID:      id,
			Key:     fmt.Sprintf("%s#%s", b.boardID, id),
			BoardID: b.boardID,
			Title:   title,
			Body:    strings.TrimSpace(in.Body),
			LaneID:  laneID,
			Author:  actorAuthor(actor),
			Labels:  slices.Clone(in.Labels),
			Created: now,
			Updated: now,
		},
		path: filepath.Join(laneDir, filename),
	}
	if err := safefile.Write(doc.path, renderTicket(doc), 0o600); err != nil {
		return board.Item{}, err
	}
	return doc.item.Clone(), nil
}

// Edit updates title, body, and/or labels of an existing Markdown ticket file.
func (b *Backend) Edit(ctx context.Context, _ board.Actor, itemID string, patch board.EditPatch) (board.Item, error) {
	if err := ctx.Err(); err != nil {
		return board.Item{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	_, docs, _, err := b.scanLocked()
	if err != nil {
		return board.Item{}, err
	}
	doc, ok := findDoc(docs, itemID)
	if !ok {
		return board.Item{}, fmt.Errorf("%w: %s", board.ErrItemNotFound, itemID)
	}

	if patch.Title != nil {
		title := strings.TrimSpace(*patch.Title)
		if title == "" {
			return board.Item{}, fmt.Errorf("%w: title is required", board.ErrInvalidConfig)
		}
		doc.item.Title = title
	}
	if patch.Body != nil {
		doc.item.Body = strings.TrimSpace(*patch.Body)
	}
	if patch.Labels != nil {
		doc.item.Labels = slices.Clone(*patch.Labels)
	}
	doc.item.Updated = b.now().UTC()
	if err := safefile.Write(doc.path, renderTicket(doc), 0o600); err != nil {
		return board.Item{}, err
	}
	return doc.item.Clone(), nil
}

// Move atomically moves a ticket's .md file from its current lane folder to laneID.
func (b *Backend) Move(ctx context.Context, _ board.Actor, itemID, laneID string) (board.Item, error) {
	if err := ctx.Err(); err != nil {
		return board.Item{}, err
	}
	laneID = strings.TrimSpace(laneID)
	if !validLaneName(laneID) {
		return board.Item{}, fmt.Errorf("%w: invalid lane %q", board.ErrInvalidConfig, laneID)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	_, docs, _, err := b.scanLocked()
	if err != nil {
		return board.Item{}, err
	}
	doc, ok := findDoc(docs, itemID)
	if !ok {
		return board.Item{}, fmt.Errorf("%w: %s", board.ErrItemNotFound, itemID)
	}
	if doc.item.LaneID == laneID {
		return doc.item.Clone(), nil
	}

	targetDir := filepath.Join(b.rootDir, laneID)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return board.Item{}, err
	}
	oldPath := doc.path
	newPath := filepath.Join(targetDir, filepath.Base(oldPath))
	doc.item.LaneID = laneID
	doc.item.Updated = b.now().UTC()
	if err := safefile.Write(oldPath, renderTicket(doc), 0o600); err != nil {
		return board.Item{}, err
	}
	if err := os.Rename(oldPath, newPath); err != nil {
		return board.Item{}, err
	}
	doc.path = newPath
	return doc.item.Clone(), nil
}

// Comment appends a structured comment under ## Comments in the ticket's .md file.
func (b *Backend) Comment(ctx context.Context, actor board.Actor, itemID, body string) (board.ItemComment, error) {
	if err := ctx.Err(); err != nil {
		return board.ItemComment{}, err
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return board.ItemComment{}, fmt.Errorf("%w: comment body is required", board.ErrInvalidConfig)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	_, docs, _, err := b.scanLocked()
	if err != nil {
		return board.ItemComment{}, err
	}
	doc, ok := findDoc(docs, itemID)
	if !ok {
		return board.ItemComment{}, fmt.Errorf("%w: %s", board.ErrItemNotFound, itemID)
	}

	now := b.now().UTC()
	cmt := board.ItemComment{
		ID:       nextCommentID(doc.item.Comments),
		Author:   actorAuthor(actor),
		AuthorID: actor.UserID,
		Body:     trimmed,
		Created:  now,
		Updated:  now,
	}
	doc.item.Comments = append(doc.item.Comments, cmt)
	doc.item.Updated = now
	if err := safefile.Write(doc.path, renderTicket(doc), 0o600); err != nil {
		return board.ItemComment{}, err
	}
	return cmt, nil
}

func (b *Backend) scanLocked() ([]board.Lane, []ticketDoc, string, error) {
	lanes, err := b.discoverLanesLocked()
	if err != nil {
		return nil, nil, "", err
	}

	h := sha256.New()
	var docs []ticketDoc

	for _, lane := range lanes {
		fmt.Fprintf(h, "lane:%s:%s:%t\n", lane.ID, lane.Name, lane.Terminal)
		laneDir := filepath.Join(b.rootDir, lane.ID)
		entries, err := os.ReadDir(laneDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, "", err
		}

		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			fullPath := filepath.Join(laneDir, e.Name())
			raw, err := os.ReadFile(fullPath)
			if err != nil {
				return nil, nil, "", err
			}
			var modTime time.Time
			if info, err := e.Info(); err == nil {
				modTime = info.ModTime()
			}
			fmt.Fprintf(h, "file:%s/%s\n", lane.ID, e.Name())
			h.Write(raw)
			h.Write([]byte{'\n'})
			docs = append(docs, parseTicket(b.boardID, lane.ID, fullPath, raw, modTime))
		}
	}

	etag := hex.EncodeToString(h.Sum(nil)[:12])
	return lanes, docs, etag, nil
}

func (b *Backend) discoverLanesLocked() ([]board.Lane, error) {
	var lanes []board.Lane
	yamlPath := filepath.Join(b.rootDir, "board.yaml")
	if raw, err := os.ReadFile(yamlPath); err == nil {
		lanes = parseBoardYAML(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	entries, err := os.ReadDir(b.rootDir)
	if errors.Is(err, os.ErrNotExist) {
		return lanes, nil
	}
	if err != nil {
		return nil, err
	}

	var extra []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if !hasLane(lanes, e.Name()) {
			extra = append(extra, e.Name())
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		lanes = append(lanes, board.Lane{
			ID:       id,
			Name:     humanizeID(id),
			Terminal: isDefaultTerminal(id),
			Order:    len(lanes),
		})
	}
	return lanes, nil
}

func findDoc(docs []ticketDoc, itemID string) (ticketDoc, bool) {
	for _, d := range docs {
		if d.item.ID == itemID {
			return d, true
		}
	}
	return ticketDoc{}, false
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
