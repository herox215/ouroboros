package board

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMigrateLegacyLossless(t *testing.T) {
	root := t.TempDir()
	cfgStore := NewConfigStore(root)
	legacyPath := filepath.Join(root, "board.json")
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	// Missing legacy file -> no-op.
	migrated, data, err := MigrateLegacy(legacyPath, cfgStore, now)
	if err != nil || migrated || data != nil {
		t.Fatalf("expected no-op for missing legacy file, got %v, %+v, %v", migrated, data, err)
	}

	// Create a rich legacy snapshot covering all metadata fields & edge cases.
	snap := legacySnapshot{
		Next: 4,
		Tickets: []legacyTicket{
			{
				ID:        1,
				Title:     "Build auth",
				Text:      "Implement OAuth flow",
				Directory: "/work/app",
				Column:    Blocked,
				Reason:    "waiting on client id",
				From:      Progress,
				Created:   now.Add(-2 * time.Hour),
				Changed:   now.Add(-time.Hour),
				Notes: []legacyNote{
					{At: now.Add(-time.Hour), By: "thread", Text: "started"},
				},
			},
			{
				ID:      2,
				Title:   "Ship release",
				Text:    "",
				Column:  Done,
				Result:  "released v1.0",
				Reason:  "manual hold cleared",
				Created: now.Add(-3 * time.Hour),
			},
			{
				ID:     3,
				Title:  "Unknown column ticket",
				Text:   "plain body",
				Column: "weird-col",
			},
		},
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		t.Fatalf("marshal legacy snapshot: %v", err)
	}
	if err := os.WriteFile(legacyPath, raw, 0o600); err != nil {
		t.Fatalf("write legacy board.json: %v", err)
	}

	migrated, data, err = MigrateLegacy(legacyPath, cfgStore, now)
	if err != nil {
		t.Fatalf("MigrateLegacy: %v", err)
	}
	if !migrated || data == nil {
		t.Fatalf("expected migrated=true and non-nil data")
	}
	if data.Board.ID != "local" || data.Board.Source != SourceLocal || !data.Board.ListenMentions {
		t.Fatalf("unexpected board config: %+v", data.Board)
	}
	if data.NextID != 4 || len(data.Lanes) != 5 || len(data.Items) != 3 {
		t.Fatalf("unexpected migrated counts: next=%d lanes=%d items=%d", data.NextID, len(data.Lanes), len(data.Items))
	}

	// Ticket 1: lossless metadata + comment.
	it1 := data.Items[0]
	if it1.ID != "1" || it1.Key != "local#1" || it1.LaneID != Blocked {
		t.Fatalf("unexpected item 1: %+v", it1)
	}
	for _, want := range []string{"Implement OAuth flow", "Directory: /work/app", "Blocked (from progress): waiting on client id"} {
		if !strings.Contains(it1.Body, want) {
			t.Fatalf("item 1 body missing %q: %q", want, it1.Body)
		}
	}
	if len(it1.Comments) != 1 || it1.Comments[0].Author != "thread" || it1.Comments[0].Body != "started" {
		t.Fatalf("unexpected item 1 comments: %+v", it1.Comments)
	}

	// Ticket 2: empty text with Result & Reason without From, Updated defaults to Created.
	it2 := data.Items[1]
	if !strings.Contains(it2.Body, "Blocked: manual hold cleared") || !strings.Contains(it2.Body, "Result: released v1.0") {
		t.Fatalf("unexpected item 2 body: %q", it2.Body)
	}
	if !it2.Updated.Equal(it2.Created) {
		t.Fatalf("expected item 2 Updated to default to Created")
	}

	// Ticket 3: unknown column falls back to New, zero Created defaults to now.
	it3 := data.Items[2]
	if it3.LaneID != New || it3.Body != "plain body" || !it3.Created.Equal(now) {
		t.Fatalf("unexpected item 3: %+v", it3)
	}

	// Running MigrateLegacy again is a no-op because boards.json now has a board.
	migrated2, data2, err := MigrateLegacy(legacyPath, cfgStore, now)
	if err != nil || migrated2 || data2 != nil {
		t.Fatalf("expected second MigrateLegacy to be no-op, got %v, %+v, %v", migrated2, data2, err)
	}
}

func TestMigrateLegacyErrors(t *testing.T) {
	now := time.Now().UTC()

	// Error loading cfgStore (corrupt boards.json).
	root1 := t.TempDir()
	cs1 := NewConfigStore(root1)
	if err := os.MkdirAll(filepath.Dir(cs1.Path()), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(cs1.Path(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt boards.json: %v", err)
	}
	if _, _, err := MigrateLegacy(filepath.Join(root1, "board.json"), cs1, now); err == nil {
		t.Fatal("expected error when cfgStore.Load fails")
	}

	// Stat error (invalid path with NUL byte).
	root2 := t.TempDir()
	if _, _, err := MigrateLegacy("bad\x00path", NewConfigStore(root2), now); err == nil {
		t.Fatal("expected stat error on NUL path")
	}

	// Corrupt legacy board.json.
	legacyCorrupt := filepath.Join(root2, "board.json")
	if err := os.WriteFile(legacyCorrupt, []byte("{broken"), 0o600); err != nil {
		t.Fatalf("write corrupt legacy: %v", err)
	}
	if _, _, err := MigrateLegacy(legacyCorrupt, NewConfigStore(root2), now); err == nil {
		t.Fatal("expected error reading corrupt legacy board.json")
	}

	// Error saving migrated config (boards path is a regular file).
	root3 := t.TempDir()
	legacyOK := filepath.Join(root3, "board.json")
	if err := os.WriteFile(legacyOK, []byte(`{"next":0,"tickets":[]}`), 0o600); err != nil {
		t.Fatalf("write valid legacy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root3, "boards"), []byte("block"), 0o600); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}
	// Note: cs.Load() fails with ENOTDIR when boards is a file, so test Upsert failure
	// by making boards/ directory read-only instead.
	root4 := t.TempDir()
	legacyOK4 := filepath.Join(root4, "board.json")
	if err := os.WriteFile(legacyOK4, []byte(`{"next":0,"tickets":[]}`), 0o600); err != nil {
		t.Fatalf("write valid legacy: %v", err)
	}
	boardsDir := filepath.Join(root4, "boards")
	if err := os.MkdirAll(boardsDir, 0o500); err != nil {
		t.Fatalf("mkdir ro: %v", err)
	}
	defer os.Chmod(boardsDir, 0o700)
	if _, _, err := MigrateLegacy(legacyOK4, NewConfigStore(root4), now); err == nil {
		t.Fatal("expected error when cfgStore.Upsert cannot write")
	}
	// Unreadable legacy file (directory instead of file).
	rootReadErr := t.TempDir()
	legacyDirPath := filepath.Join(rootReadErr, "board.json")
	if err := os.MkdirAll(legacyDirPath, 0o700); err != nil {
		t.Fatalf("mkdir legacy dir: %v", err)
	}
	if _, _, err := MigrateLegacy(legacyDirPath, NewConfigStore(rootReadErr), now); err == nil {
		t.Fatal("expected error reading directory as legacy board.json")
	}
}
