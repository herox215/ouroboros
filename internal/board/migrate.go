package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

type legacySnapshot struct {
	Next    int            `json:"next"`
	Tickets []legacyTicket `json:"tickets"`
}

type legacyTicket struct {
	ID        int          `json:"id"`
	Title     string       `json:"title"`
	Text      string       `json:"text"`
	Directory string       `json:"directory,omitempty"`
	Column    string       `json:"column"`
	Reason    string       `json:"reason,omitempty"`
	From      string       `json:"from,omitempty"`
	Result    string       `json:"result,omitempty"`
	Created   time.Time    `json:"created"`
	Changed   time.Time    `json:"changed"`
	Notes     []legacyNote `json:"notes,omitempty"`
}

type legacyNote struct {
	At   time.Time `json:"at"`
	By   string    `json:"by"`
	Text string    `json:"text"`
}

func readLegacySnapshot(path string) (legacySnapshot, error) {
	var s legacySnapshot
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("the board %s cannot be read: %w", path, err)
	}
	return s, nil
}

// LegacyData holds the converted board config, lanes, and items produced by
// MigrateLegacy from an older OURO_HOME/board.json file.
type LegacyData struct {
	Board  BoardConfig
	Lanes  []Lane
	Items  []Item
	NextID int
}

// MigrateLegacy reads an existing legacy OURO_HOME/board.json at legacyPath
// when cfgStore has no boards configured yet, registers a default "local"
// BoardConfig in cfgStore, and returns the losslessly converted lanes and
// items. It returns (false, nil, nil) when boards already exist or when
// legacyPath does not exist.
func MigrateLegacy(legacyPath string, cfgStore *ConfigStore, now time.Time) (bool, *LegacyData, error) {
	existing, err := cfgStore.Load()
	if err != nil {
		return false, nil, err
	}
	if len(existing) > 0 {
		return false, nil, nil
	}
	if _, err := os.Stat(legacyPath); errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	} else if err != nil {
		return false, nil, err
	}

	snap, err := readLegacySnapshot(legacyPath)
	if err != nil {
		return false, nil, err
	}

	cfg := BoardConfig{
		ID:             "local",
		Name:           "Local Board",
		Source:         SourceLocal,
		ListenMentions: true,
	}
	lanes := DefaultLocalLanes()
	items := make([]Item, 0, len(snap.Tickets))
	for _, t := range snap.Tickets {
		items = append(items, convertLegacyTicket(cfg.ID, t, now))
	}

	if err := cfgStore.Upsert(cfg); err != nil {
		return false, nil, err
	}

	return true, &LegacyData{
		Board:  cfg,
		Lanes:  lanes,
		Items:  items,
		NextID: snap.Next,
	}, nil
}

func convertLegacyTicket(boardID string, t legacyTicket, now time.Time) Item {
	id := strconv.Itoa(t.ID)
	laneID := t.Column
	if !slices.Contains(Columns, laneID) {
		laneID = New
	}
	created := t.Created
	if created.IsZero() {
		created = now
	}
	updated := t.Changed
	if updated.IsZero() {
		updated = created
	}

	body := formatLegacyBody(t)
	comments := make([]ItemComment, 0, len(t.Notes))
	for i, n := range t.Notes {
		comments = append(comments, ItemComment{
			ID:      fmt.Sprintf("legacy-%d-%d", t.ID, i+1),
			Author:  n.By,
			Body:    n.Text,
			Created: n.At,
			Updated: n.At,
		})
	}

	return Item{
		ID:       id,
		Key:      fmt.Sprintf("%s#%d", boardID, t.ID),
		BoardID:  boardID,
		Title:    t.Title,
		Body:     body,
		LaneID:   laneID,
		Created:  created,
		Updated:  updated,
		Comments: comments,
	}
}

func formatLegacyBody(t legacyTicket) string {
	var meta []string
	if t.Directory != "" {
		meta = append(meta, "Directory: "+t.Directory)
	}
	if t.Reason != "" {
		if t.From != "" {
			meta = append(meta, fmt.Sprintf("Blocked (from %s): %s", t.From, t.Reason))
		} else {
			meta = append(meta, "Blocked: "+t.Reason)
		}
	}
	if t.Result != "" {
		meta = append(meta, "Result: "+t.Result)
	}
	if len(meta) == 0 {
		return t.Text
	}
	if t.Text == "" {
		return strings.Join(meta, "\n")
	}
	return t.Text + "\n\n---\n" + strings.Join(meta, "\n")
}
