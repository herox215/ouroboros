package local

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"ouroboros/internal/board"
)

func TestRegisterAndNew(t *testing.T) {
	dir := t.TempDir()

	if err := Register(nil, dir); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Register(nil) = %v, want ErrInvalidConfig", err)
	}
	reg := board.NewRegistry()
	if err := Register(reg, "   "); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Register(empty dir) = %v, want ErrInvalidConfig", err)
	}
	if err := Register(reg, dir); err != nil {
		t.Fatalf("Register() unexpected error: %v", err)
	}

	b, err := reg.Build(board.BoardConfig{
		ID:     "main",
		Name:   "Main",
		Source: board.SourceLocal,
	})
	if err != nil {
		t.Fatalf("Build() error: %v", err)
	}
	lb, ok := b.(*Backend)
	if !ok {
		t.Fatalf("Build() returned %T, want *Backend", b)
	}
	wantPath := filepath.Join(dir, "boards", "main", "board.json")
	if lb.Path() != wantPath {
		t.Fatalf("Path() = %q, want %q", lb.Path(), wantPath)
	}

	if _, err := New("", "main"); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("New(empty dir) = %v, want ErrInvalidConfig", err)
	}
	if _, err := New(dir, "../bad"); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("New(bad id) = %v, want ErrInvalidConfig", err)
	}
}

func TestCRUDAndSync(t *testing.T) {
	dir := t.TempDir()
	b, err := New(dir, "local")
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	b.now = func() time.Time {
		now = now.Add(time.Minute)
		return now
	}

	ctx := context.Background()

	// Initial Sync on non-existent file returns DefaultLocalLanes and Changed=true.
	res, err := b.Sync(ctx, board.SyncCursor{})
	if err != nil {
		t.Fatalf("initial Sync() error: %v", err)
	}
	if !res.Changed || len(res.Lanes) != len(board.DefaultLocalLanes()) || len(res.Items) != 0 || len(res.Events) != 0 {
		t.Fatalf("unexpected initial Sync result: %+v", res)
	}

	// Second Sync with same cursor reports Changed=false.
	res2, err := b.Sync(ctx, res.Cursor)
	if err != nil {
		t.Fatalf("second Sync() error: %v", err)
	}
	if res2.Changed {
		t.Fatalf("expected Changed=false on unchanged empty board")
	}

	// Create item with default lane and Handle author.
	it1, err := b.Create(ctx, board.Actor{Handle: "alice", AgentID: "a1"}, board.CreateInput{
		Title:  "First ticket",
		Body:   "Details",
		Labels: []string{"bug"},
	})
	if err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	if it1.ID != "1" || it1.Key != "local#1" || it1.LaneID != board.New || it1.Author != "alice" {
		t.Fatalf("unexpected item1: %+v", it1)
	}

	// Create item with explicit lane and AgentID/UserID fallback.
	it2, err := b.Create(ctx, board.Actor{AgentID: "coder"}, board.CreateInput{
		Title:  "Second ticket",
		LaneID: board.Ready,
	})
	if err != nil {
		t.Fatalf("Create(it2) error: %v", err)
	}
	if it2.Author != "coder" || it2.LaneID != board.Ready {
		t.Fatalf("unexpected item2: %+v", it2)
	}
	it3, err := b.Create(ctx, board.Actor{UserID: "u-99"}, board.CreateInput{
		Title: "Third ticket",
	})
	if err != nil {
		t.Fatalf("Create(it3) error: %v", err)
	}
	if it3.Author != "u-99" {
		t.Fatalf("expected UserID fallback author, got %q", it3.Author)
	}

	// Comment on it1 before Sync so EventItemCreated + EventComment are both emitted.
	cmt1, err := b.Comment(ctx, board.Actor{Handle: "bob", UserID: "u-bob"}, it1.ID, "Hello @coder")
	if err != nil {
		t.Fatalf("Comment() error: %v", err)
	}
	if cmt1.ID != "c-1" || cmt1.Author != "bob" || cmt1.AuthorID != "u-bob" {
		t.Fatalf("unexpected comment: %+v", cmt1)
	}

	// Sync detects created items + comment on newly created item.
	res3, err := b.Sync(ctx, res2.Cursor)
	if err != nil {
		t.Fatalf("Sync() after creates error: %v", err)
	}
	if !res3.Changed || len(res3.Items) != 3 {
		t.Fatalf("expected 3 items, got %+v", res3)
	}
	var gotCreated, gotComments int
	for _, ev := range res3.Events {
		switch ev.Kind {
		case board.EventItemCreated:
			gotCreated++
		case board.EventComment:
			gotComments++
		}
	}
	if gotCreated != 3 || gotComments != 1 {
		t.Fatalf("expected 3 created + 1 comment events, got %+v", res3.Events)
	}

	// Unchanged sync after creates.
	res4, err := b.Sync(ctx, res3.Cursor)
	if err != nil {
		t.Fatalf("Sync() unchanged error: %v", err)
	}
	if res4.Changed {
		t.Fatalf("expected Changed=false")
	}

	// Edit title, body, labels.
	newTitle := "Updated title"
	newBody := "Updated body"
	newLabels := []string{"feat", "p1"}
	edited, err := b.Edit(ctx, board.Actor{}, it1.ID, board.EditPatch{
		Title:  &newTitle,
		Body:   &newBody,
		Labels: &newLabels,
	})
	if err != nil {
		t.Fatalf("Edit() error: %v", err)
	}
	if edited.Title != newTitle || edited.Body != newBody || !slices.Equal(edited.Labels, newLabels) {
		t.Fatalf("unexpected edited item: %+v", edited)
	}

	// Move item to same lane is a no-op.
	sameMoved, err := b.Move(ctx, board.Actor{}, it1.ID, board.New)
	if err != nil {
		t.Fatalf("Move(same lane) error: %v", err)
	}
	if sameMoved.LaneID != board.New {
		t.Fatalf("expected lane %q, got %q", board.New, sameMoved.LaneID)
	}

	// Move item to progress and add another comment.
	moved, err := b.Move(ctx, board.Actor{}, it1.ID, board.Progress)
	if err != nil {
		t.Fatalf("Move() error: %v", err)
	}
	if moved.LaneID != board.Progress {
		t.Fatalf("expected lane %q, got %q", board.Progress, moved.LaneID)
	}
	cmt2, err := b.Comment(ctx, board.Actor{Handle: "carol"}, it1.ID, "Looks good")
	if err != nil {
		t.Fatalf("Comment(2) error: %v", err)
	}
	if cmt2.ID != "c-2" {
		t.Fatalf("expected c-2, got %q", cmt2.ID)
	}

	// Sync emits EventLaneEnter and EventComment for existing item.
	res5, err := b.Sync(ctx, res4.Cursor)
	if err != nil {
		t.Fatalf("Sync() after move/comment error: %v", err)
	}
	if !res5.Changed || len(res5.Events) != 2 {
		t.Fatalf("expected 2 events (lane_enter + comment), got %+v", res5.Events)
	}
	if res5.Events[0].Kind != board.EventLaneEnter || res5.Events[0].FromLaneID != board.New || res5.Events[0].LaneID != board.Progress {
		t.Fatalf("unexpected lane_enter event: %+v", res5.Events[0])
	}
	if res5.Events[1].Kind != board.EventComment || res5.Events[1].CommentID != "c-2" {
		t.Fatalf("unexpected comment event: %+v", res5.Events[1])
	}
}

func TestDynamicLanesAndLegacyImport(t *testing.T) {
	dir := t.TempDir()
	b, err := New(dir, "local")
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	// Default lanes before file exists.
	lanes, err := b.Lanes()
	if err != nil {
		t.Fatalf("Lanes() error: %v", err)
	}
	if len(lanes) != len(board.DefaultLocalLanes()) {
		t.Fatalf("expected default lanes, got %+v", lanes)
	}

	// Validation errors in SetLanes.
	if err := b.SetLanes(nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("SetLanes(nil) = %v, want ErrInvalidConfig", err)
	}
	if err := b.SetLanes([]board.Lane{{ID: "  "}}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("SetLanes(blank id) = %v, want ErrInvalidConfig", err)
	}
	if err := b.SetLanes([]board.Lane{{ID: "a"}, {ID: "a"}}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("SetLanes(dup) = %v, want ErrInvalidConfig", err)
	}

	// Add/rename/reorder/remove lanes.
	if err := b.SetLanes([]board.Lane{
		{ID: "triage"}, // empty name defaults to ID
		{ID: "doing", Name: "Doing"},
		{ID: "shipped", Name: "Shipped", Terminal: true},
	}); err != nil {
		t.Fatalf("SetLanes() error: %v", err)
	}
	lanes, err = b.Lanes()
	if err != nil {
		t.Fatalf("Lanes() error: %v", err)
	}
	if len(lanes) != 3 || lanes[0].Name != "triage" || lanes[2].Order != 2 || !lanes[2].Terminal {
		t.Fatalf("unexpected lanes: %+v", lanes)
	}

	// Create item in "doing", then removing "doing" fails.
	ctx := context.Background()
	if _, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "Work", LaneID: "doing"}); err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	if err := b.SetLanes([]board.Lane{{ID: "triage"}}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("SetLanes(removing occupied lane) = %v, want ErrInvalidConfig", err)
	}

	// ImportLegacy validation & import (with empty lanes falling back to defaults).
	if err := b.ImportLegacy(nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("ImportLegacy(nil) = %v, want ErrInvalidConfig", err)
	}
	err = b.ImportLegacy(&board.LegacyData{
		NextID: 5,
		Items: []board.Item{
			{
				ID:     "10",
				Key:    "local#10",
				Title:  "Legacy ticket",
				LaneID: board.Ready,
				Comments: []board.ItemComment{
					{ID: "c-4", Body: "old note"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ImportLegacy() error: %v", err)
	}
	it, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "After import"})
	if err != nil {
		t.Fatalf("Create after import error: %v", err)
	}
	if it.ID != "11" {
		t.Fatalf("expected next ID 11 after importing item 10, got %q", it.ID)
	}
	cmt, err := b.Comment(ctx, board.Actor{}, it.ID, "first new comment")
	if err != nil {
		t.Fatalf("Comment after import error: %v", err)
	}
	if cmt.ID != "c-5" {
		t.Fatalf("expected next comment c-5 after importing c-4, got %q", cmt.ID)
	}
}

func TestValidationContextAndIOErrors(t *testing.T) {
	dir := t.TempDir()
	b, err := New(dir, "local")
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := b.Sync(canceled, board.SyncCursor{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync(canceled) = %v", err)
	}
	if _, err := b.Create(canceled, board.Actor{}, board.CreateInput{Title: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create(canceled) = %v", err)
	}
	if _, err := b.Edit(canceled, board.Actor{}, "1", board.EditPatch{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Edit(canceled) = %v", err)
	}
	if _, err := b.Move(canceled, board.Actor{}, "1", board.Done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Move(canceled) = %v", err)
	}
	if _, err := b.Comment(canceled, board.Actor{}, "1", "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Comment(canceled) = %v", err)
	}

	ctx := context.Background()
	if _, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "   "}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Create(empty title) = %v", err)
	}
	if _, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "ok", LaneID: "nope"}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Create(unknown lane) = %v", err)
	}
	if _, err := b.Edit(ctx, board.Actor{}, "999", board.EditPatch{}); !errors.Is(err, board.ErrItemNotFound) {
		t.Fatalf("Edit(missing) = %v", err)
	}
	if _, err := b.Move(ctx, board.Actor{}, "999", "nope"); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Move(unknown lane) = %v", err)
	}
	if _, err := b.Move(ctx, board.Actor{}, "999", board.Done); !errors.Is(err, board.ErrItemNotFound) {
		t.Fatalf("Move(missing) = %v", err)
	}
	if _, err := b.Comment(ctx, board.Actor{}, "999", "  "); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Comment(empty) = %v", err)
	}
	if _, err := b.Comment(ctx, board.Actor{}, "999", "hi"); !errors.Is(err, board.ErrItemNotFound) {
		t.Fatalf("Comment(missing) = %v", err)
	}

	it, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "Valid"})
	if err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	blank := "   "
	if _, err := b.Edit(ctx, board.Actor{}, it.ID, board.EditPatch{Title: &blank}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Edit(blank title) = %v", err)
	}

	// Corrupt snapshot JSON in cursor.Extra and null items snapshot are handled gracefully.
	if _, ok := decodeSnapshot(map[string]string{snapshotCursorKey: "{bad"}); ok {
		t.Fatalf("expected decodeSnapshot to reject invalid JSON")
	}
	snap, ok := decodeSnapshot(map[string]string{snapshotCursorKey: `{}`})
	if !ok || snap.Items == nil {
		t.Fatalf("expected decodeSnapshot to initialize nil Items map")
	}

	// External hand-edited JSON with empty lanes, 0 NextID, 0 NextCmt, empty BoardID.
	external := storeData{
		Items: []board.Item{
			{ID: "7", Title: "External", LaneID: board.New, Comments: []board.ItemComment{{ID: "c-3", Body: "hi"}}},
		},
	}
	raw, _ := json.Marshal(external)
	if err := os.WriteFile(b.Path(), raw, 0o600); err != nil {
		t.Fatalf("WriteFile() error: %v", err)
	}
	res, err := b.Sync(ctx, board.SyncCursor{})
	if err != nil {
		t.Fatalf("Sync(external) error: %v", err)
	}
	if len(res.Lanes) != len(board.DefaultLocalLanes()) || res.Items[0].BoardID != "local" {
		t.Fatalf("unexpected external sync result: %+v", res)
	}

	// Corrupt board.json triggers load errors across all methods.
	if err := os.WriteFile(b.Path(), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("WriteFile(corrupt) error: %v", err)
	}
	if _, err := b.Lanes(); err == nil {
		t.Fatalf("Lanes(corrupt) expected error")
	}
	if err := b.SetLanes(board.DefaultLocalLanes()); err == nil {
		t.Fatalf("SetLanes(corrupt) expected error")
	}
	if err := b.ImportLegacy(&board.LegacyData{}); err == nil {
		t.Fatalf("ImportLegacy(corrupt) expected error")
	}
	if _, err := b.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatalf("Sync(corrupt) expected error")
	}
	if _, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "x"}); err == nil {
		t.Fatalf("Create(corrupt) expected error")
	}
	if _, err := b.Edit(ctx, board.Actor{}, "1", board.EditPatch{}); err == nil {
		t.Fatalf("Edit(corrupt) expected error")
	}
	if _, err := b.Move(ctx, board.Actor{}, "1", board.Done); err == nil {
		t.Fatalf("Move(corrupt) expected error")
	}
	if _, err := b.Comment(ctx, board.Actor{}, "1", "hi"); err == nil {
		t.Fatalf("Comment(corrupt) expected error")
	}

	// MkdirAll error on saveLocked (read-only dataDir so ReadFile returns ErrNotExist, MkdirAll fails).
	roRoot := t.TempDir()
	if err := os.Chmod(roRoot, 0o500); err != nil {
		t.Fatalf("Chmod(roRoot) error: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roRoot, 0o700) })
	bBlocked, err := New(roRoot, "local")
	if err != nil {
		t.Fatalf("New(blocked) error: %v", err)
	}
	if _, err := bBlocked.Create(ctx, board.Actor{}, board.CreateInput{Title: "x"}); err == nil {
		t.Fatalf("Create(blocked) expected error")
	}

	// Read error where board.json itself is a directory (os.ReadFile fails with non-ErrNotExist).
	dirAsFile := t.TempDir()
	bDirFile, err := New(dirAsFile, "local")
	if err != nil {
		t.Fatalf("New(dirAsFile) error: %v", err)
	}
	if err := os.MkdirAll(bDirFile.Path(), 0o700); err != nil {
		t.Fatalf("MkdirAll error: %v", err)
	}
	if _, err := bDirFile.Lanes(); err == nil {
		t.Fatalf("Lanes(dirAsFile) expected error")
	}

	// Save failure on Edit, Move, Comment when directory is read-only.
	roDir := t.TempDir()
	bRO, err := New(roDir, "local")
	if err != nil {
		t.Fatalf("New(ro) error: %v", err)
	}
	itRO, err := bRO.Create(ctx, board.Actor{}, board.CreateInput{Title: "RO"})
	if err != nil {
		t.Fatalf("Create(ro) error: %v", err)
	}
	parentDir := filepath.Dir(bRO.Path())
	if err := os.Chmod(parentDir, 0o500); err != nil {
		t.Fatalf("Chmod(0500) error: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(parentDir, 0o700) })

	titleRO := "New"
	if _, err := bRO.Edit(ctx, board.Actor{}, itRO.ID, board.EditPatch{Title: &titleRO}); err == nil {
		t.Fatalf("Edit(ro) expected error")
	}
	if _, err := bRO.Move(ctx, board.Actor{}, itRO.ID, board.Done); err == nil {
		t.Fatalf("Move(ro) expected error")
	}
	if _, err := bRO.Comment(ctx, board.Actor{}, itRO.ID, "hi"); err == nil {
		t.Fatalf("Comment(ro) expected error")
	}
}
