package board

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestConfigStoreCRUDAndErrors(t *testing.T) {
	root := t.TempDir()
	cs := NewConfigStore(root)

	wantPath := filepath.Join(root, "boards", "boards.json")
	if cs.Path() != wantPath {
		t.Fatalf("got path %q, want %q", cs.Path(), wantPath)
	}

	// Missing file returns empty slice.
	cfgs, err := cs.Load()
	if err != nil || len(cfgs) != 0 {
		t.Fatalf("expected empty load, got %v, %v", cfgs, err)
	}

	// Get and Delete on missing board return ErrBoardNotFound.
	if _, err := cs.Get("nope"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound on Get, got %v", err)
	}
	if err := cs.Delete("nope"); !errors.Is(err, ErrBoardNotFound) {
		t.Fatalf("expected ErrBoardNotFound on Delete, got %v", err)
	}

	// Upsert invalid config fails.
	if err := cs.Upsert(BoardConfig{ID: "bad/id"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on Upsert, got %v", err)
	}

	// Save duplicate IDs fails.
	c1 := BoardConfig{ID: "local", Name: "Local", Source: SourceLocal, ListenMentions: true}
	if err := cs.Save([]BoardConfig{c1, c1}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on duplicate Save, got %v", err)
	}
	// Save invalid entry fails.
	if err := cs.Save([]BoardConfig{{ID: ""}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on invalid Save, got %v", err)
	}

	// Upsert insert + update + Get + Delete.
	if err := cs.Upsert(c1); err != nil {
		t.Fatalf("upsert c1: %v", err)
	}
	c2 := BoardConfig{ID: "gh", Name: "GitHub", Source: SourceGitHub, Repo: "org/repo", ListenMentions: false}
	if err := cs.Upsert(c2); err != nil {
		t.Fatalf("upsert c2: %v", err)
	}
	c1Updated := c1
	c1Updated.Name = "Local Renamed"
	if err := cs.Upsert(c1Updated); err != nil {
		t.Fatalf("upsert c1 update: %v", err)
	}

	got, err := cs.Get("local")
	if err != nil || got.Name != "Local Renamed" || !got.ListenMentions {
		t.Fatalf("unexpected Get(local): %+v, %v", got, err)
	}
	gotGH, err := cs.Get("gh")
	if err != nil || gotGH.ListenMentions {
		t.Fatalf("unexpected Get(gh): %+v, %v", gotGH, err)
	}

	if err := cs.Delete("local"); err != nil {
		t.Fatalf("delete local: %v", err)
	}
	cfgs, err = cs.Load()
	if err != nil || len(cfgs) != 1 || cfgs[0].ID != "gh" {
		t.Fatalf("unexpected Load after Delete: %+v, %v", cfgs, err)
	}

	// Corrupt JSON returns error on Load, Get, Upsert, Delete.
	if err := os.WriteFile(cs.Path(), []byte("{broken"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := cs.Load(); err == nil {
		t.Fatal("expected Load error on corrupt JSON")
	}
	if _, err := cs.Get("gh"); err == nil {
		t.Fatal("expected Get error on corrupt JSON")
	}
	if err := cs.Upsert(c1); err == nil {
		t.Fatal("expected Upsert error on corrupt JSON")
	}
	if err := cs.Delete("gh"); err == nil {
		t.Fatal("expected Delete error on corrupt JSON")
	}

	// Non-ENOENT read error (path is a directory) and MkdirAll failure (parent is a file).
	dirStore := NewConfigStore(t.TempDir())
	if err := os.MkdirAll(dirStore.Path(), 0o700); err != nil {
		t.Fatalf("mkdir boards.json: %v", err)
	}
	if _, err := dirStore.Load(); err == nil {
		t.Fatal("expected read error when boards.json is a directory")
	}

	blockedRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(blockedRoot, "boards"), []byte("file"), 0o600); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}
	if err := NewConfigStore(blockedRoot).Save([]BoardConfig{c1}); err == nil {
		t.Fatal("expected Save error when boards parent is a file")
	}
}

func TestRuntimeStorePersistenceAndBounds(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

	if _, err := OpenRuntimeStore(root, "../escape"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for bad boardID, got %v", err)
	}

	rs, err := OpenRuntimeStore(root, "ouro")
	if err != nil {
		t.Fatalf("open runtime store: %v", err)
	}
	wantPath := filepath.Join(root, "boards", "ouro", "state.json")
	if rs.Path() != wantPath {
		t.Fatalf("got path %q, want %q", rs.Path(), wantPath)
	}

	// UpdateSync with Changed=true stores lanes, items, cursor.
	res := SyncResult{
		Changed: true,
		Cursor:  SyncCursor{Since: now, ETag: `"abc"`, Extra: map[string]string{"k": "v"}},
		Lanes:   DefaultLocalLanes(),
		Items:   []Item{{ID: "1", Key: "ouro#1", BoardID: "ouro", Title: "First", LaneID: New, Labels: []string{"p1"}}},
	}
	if err := rs.UpdateSync(res, now); err != nil {
		t.Fatalf("UpdateSync changed: %v", err)
	}

	// UpdateSync with Changed=false keeps cached lanes/items while updating cursor.
	later := now.Add(time.Minute)
	if err := rs.UpdateSync(SyncResult{Changed: false, Cursor: SyncCursor{Since: later, ETag: `"def"`}}, later); err != nil {
		t.Fatalf("UpdateSync unchanged: %v", err)
	}
	snap := rs.Snapshot()
	if snap.Cursor.ETag != `"def"` || len(snap.Items) != 1 || len(snap.Lanes) != 5 {
		t.Fatalf("unexpected snapshot after unchanged sync: %+v", snap)
	}
	// Verify Snapshot returns deep copy.
	snap.Items[0].Labels[0] = "mutated"
	if rs.Snapshot().Items[0].Labels[0] != "p1" {
		t.Fatal("Snapshot did not deep copy items")
	}

	// SeenEvents deduplication & bounded eviction.
	rs.SetMaxSeenEvents(0) // ignored
	rs.SetMaxSeenEvents(2)
	if err := rs.MarkEventSeen("  ", now); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on empty event key, got %v", err)
	}
	if err := rs.MarkEventSeen("ev-b", now); err != nil {
		t.Fatalf("mark ev-b: %v", err)
	}
	if err := rs.MarkEventSeen("ev-a", now); err != nil { // equal timestamp tests tie-breaker
		t.Fatalf("mark ev-a: %v", err)
	}
	if err := rs.MarkEventSeen("ev-c", now.Add(time.Second)); err != nil {
		t.Fatalf("mark ev-c: %v", err)
	}
	if rs.HasSeenEvent("ev-a") {
		t.Fatal("expected oldest tie-broken ev-a to be evicted")
	}
	if !rs.HasSeenEvent("ev-b") || !rs.HasSeenEvent("ev-c") {
		t.Fatal("expected ev-b and ev-c to remain")
	}

	// AgentSession CRUD + IsWarm.
	if err := rs.PutSession(AgentSession{ItemID: "", AgentID: "coder"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for missing item_id, got %v", err)
	}
	sess := AgentSession{
		SessionID:    "sess-1",
		ItemID:       "1",
		AgentID:      "coder",
		LastActive:   now,
		Summary:      "in progress",
		WorktreePath: "/wt/1",
		Branch:       "ouro/ticket-1",
		Active:       true,
	}
	if !sess.IsWarm(now.Add(15*time.Minute), DefaultWarmWindow) {
		t.Fatal("expected session to be warm within 30m")
	}
	if sess.IsWarm(now.Add(31*time.Minute), DefaultWarmWindow) {
		t.Fatal("expected session to be cold after 30m")
	}
	if sess.IsWarm(now.Add(-time.Second), DefaultWarmWindow) || (AgentSession{}).IsWarm(now, DefaultWarmWindow) || sess.IsWarm(now, 0) {
		t.Fatal("expected IsWarm false for negative age, zero LastActive, or non-positive window")
	}
	if err := rs.PutSession(sess); err != nil {
		t.Fatalf("PutSession: %v", err)
	}
	gotSess, ok := rs.Session("1", "coder")
	if !ok || gotSess.SessionID != "sess-1" {
		t.Fatalf("unexpected Session: %+v, %v", gotSess, ok)
	}
	if err := rs.DeleteSession("1", "missing"); err != nil {
		t.Fatalf("DeleteSession missing: %v", err)
	}

	// WorktreeState CRUD.
	if err := rs.PutWorktree(WorktreeState{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for empty worktree item_id, got %v", err)
	}
	wt := WorktreeState{ItemID: "1", Path: "/wt/1", Branch: "ouro/ticket-1", RepoDir: "/repo", Created: now, Updated: now}
	if err := rs.PutWorktree(wt); err != nil {
		t.Fatalf("PutWorktree: %v", err)
	}
	gotWT, ok := rs.Worktree("1")
	if !ok || gotWT.Branch != "ouro/ticket-1" {
		t.Fatalf("unexpected Worktree: %+v, %v", gotWT, ok)
	}
	if err := rs.DeleteWorktree("missing"); err != nil {
		t.Fatalf("DeleteWorktree missing: %v", err)
	}

	// Re-open from disk and verify full persistence.
	rs2, err := OpenRuntimeStore(root, "ouro")
	if err != nil {
		t.Fatalf("reopen runtime store: %v", err)
	}
	if _, ok := rs2.Session("1", "coder"); !ok {
		t.Fatal("session did not persist across reopen")
	}
	if _, ok := rs2.Worktree("1"); !ok {
		t.Fatal("worktree did not persist across reopen")
	}
	if err := rs2.DeleteSession("1", "coder"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if err := rs2.DeleteWorktree("1"); err != nil {
		t.Fatalf("DeleteWorktree: %v", err)
	}
	if _, ok := rs2.Session("1", "coder"); ok {
		t.Fatal("expected session deleted")
	}
	if _, ok := rs2.Worktree("1"); ok {
		t.Fatal("expected worktree deleted")
	}
}

func TestRuntimeStoreErrorsAndConcurrency(t *testing.T) {
	// MkdirAll error when boards is a file.
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, "boards"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := OpenRuntimeStore(blocked, "b1"); err == nil {
		t.Fatal("expected error when boards path is a file")
	}

	// Corrupt state.json and empty board_id backfill.
	root := t.TempDir()
	stateDir := filepath.Join(root, "boards", "b1")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	statePath := filepath.Join(stateDir, "state.json")
	if err := os.WriteFile(statePath, []byte("{bad"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	if _, err := OpenRuntimeStore(root, "b1"); err == nil {
		t.Fatal("expected error on corrupt state.json")
	}

	// Explicit empty board_id in JSON backfills BoardID and maps.
	if err := os.WriteFile(statePath, []byte(`{"board_id":""}`), 0o600); err != nil {
		t.Fatalf("write empty board_id state: %v", err)
	}
	rs, err := OpenRuntimeStore(root, "b1")
	if err != nil {
		t.Fatalf("open empty json state: %v", err)
	}
	if rs.Snapshot().BoardID != "b1" {
		t.Fatalf("expected BoardID backfill, got %q", rs.Snapshot().BoardID)
	}

	// Non-ENOENT read error when state.json is a directory.
	dirRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirRoot, "boards", "b2", "state.json"), 0o700); err != nil {
		t.Fatalf("mkdir state.json: %v", err)
	}
	if _, err := OpenRuntimeStore(dirRoot, "b2"); err == nil {
		t.Fatal("expected read error when state.json is a directory")
	}

	// safefile.Write failure when directory is removed before mutate.
	rmRoot := t.TempDir()
	rsRM, err := OpenRuntimeStore(rmRoot, "b3")
	if err != nil {
		t.Fatalf("open b3: %v", err)
	}
	if err := os.RemoveAll(filepath.Dir(rsRM.Path())); err != nil {
		t.Fatalf("remove dir: %v", err)
	}
	if err := rsRM.MarkEventSeen("e1", time.Now()); err == nil {
		t.Fatal("expected write error when state directory is gone")
	}

	// Concurrent writes under -race.
	var wg sync.WaitGroup
	now := time.Now().UTC()
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = rs.MarkEventSeen(SessionKey("item", string(rune('a'+i))), now.Add(time.Duration(i)*time.Second))
		}(i)
	}
	wg.Wait()
}
