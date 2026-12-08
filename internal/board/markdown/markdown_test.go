package markdown

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/board"
)

func TestRegisterAndNew(t *testing.T) {
	dir := t.TempDir()

	if err := Register(nil); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Register(nil) = %v, want ErrInvalidConfig", err)
	}
	reg := board.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatalf("Register() error: %v", err)
	}

	b, err := reg.Build(board.BoardConfig{
		ID:     "docs-board",
		Name:   "Docs",
		Source: board.SourceMarkdown,
		Path:   dir,
	})
	if err != nil {
		t.Fatalf("Build() error: %v", err)
	}
	mb, ok := b.(*Backend)
	if !ok {
		t.Fatalf("Build() returned %T, want *Backend", b)
	}
	if mb.RootDir() != dir {
		t.Fatalf("RootDir() = %q, want %q", mb.RootDir(), dir)
	}

	if _, err := New("../bad", dir); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("New(bad id) = %v", err)
	}
	if _, err := New("ok", "  "); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("New(empty path) = %v", err)
	}
}

func TestBoardYAMLAndDynamicDiscovery(t *testing.T) {
	root := t.TempDir()

	// Hidden folders and regular files in root must be ignored.
	for _, d := range []string{".git", ".ouro", "backlog", "in-progress", "done", "extra-lane"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s) error: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("ignore me"), 0o600); err != nil {
		t.Fatalf("WriteFile(README) error: %v", err)
	}

	b, err := New("md", root)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	ctx := context.Background()

	// Without board.yaml: deterministic alphabetical discovery, ignoring hidden dirs.
	res, err := b.Sync(ctx, board.SyncCursor{})
	if err != nil {
		t.Fatalf("Sync() without board.yaml error: %v", err)
	}
	gotIDs := make([]string, len(res.Lanes))
	for i, l := range res.Lanes {
		gotIDs[i] = l.ID
	}
	wantIDs := []string{"backlog", "done", "extra-lane", "in-progress"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("discovered lanes = %v, want %v", gotIDs, wantIDs)
	}
	if !res.Lanes[1].Terminal || res.Lanes[0].Terminal {
		t.Fatalf("unexpected terminal flags: %+v", res.Lanes)
	}
	if res.Lanes[3].Name != "In Progress" {
		t.Fatalf("expected humanized name 'In Progress', got %q", res.Lanes[3].Name)
	}

	// With board.yaml: explicit lane order, names, terminal overrides, plus extra discovered dir.
	yamlContent := `# Board config
title: My Board

lanes:
  - backlog
  - id: in-progress
    name: "Working On"
  - id: review
    name: 'Code Review'
    terminal: false
  - id: done
  - id: archive
    terminal: true
    not-a-kv-line
  - id: done
  - id: .hidden
other_section:
  - ignored
`
	if err := os.WriteFile(filepath.Join(root, "board.yaml"), []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("WriteFile(board.yaml) error: %v", err)
	}

	res2, err := b.Sync(ctx, res.Cursor)
	if err != nil {
		t.Fatalf("Sync() with board.yaml error: %v", err)
	}
	if !res2.Changed {
		t.Fatalf("expected Changed=true after adding board.yaml")
	}
	gotIDs2 := make([]string, len(res2.Lanes))
	for i, l := range res2.Lanes {
		gotIDs2[i] = l.ID
	}
	wantIDs2 := []string{"backlog", "in-progress", "review", "done", "archive", "extra-lane"}
	if !slices.Equal(gotIDs2, wantIDs2) {
		t.Fatalf("lanes with board.yaml = %v, want %v", gotIDs2, wantIDs2)
	}
	if res2.Lanes[1].Name != "Working On" || res2.Lanes[2].Name != "Code Review" || res2.Lanes[2].Terminal {
		t.Fatalf("unexpected lane metadata: %+v", res2.Lanes)
	}
	if !res2.Lanes[3].Terminal || !res2.Lanes[4].Terminal {
		t.Fatalf("expected done and archive to be terminal: %+v", res2.Lanes)
	}
}

func TestCRUDMoveAndHumanEditsSync(t *testing.T) {
	root := filepath.Join(t.TempDir(), "board-root") // starts non-existent
	b, err := New("proj", root)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	b.now = func() time.Time {
		now = now.Add(time.Minute)
		return now
	}
	ctx := context.Background()

	// Initial sync on non-existent directory succeeds with empty lanes/items.
	res0, err := b.Sync(ctx, board.SyncCursor{})
	if err != nil {
		t.Fatalf("initial Sync() error: %v", err)
	}
	if !res0.Changed || len(res0.Lanes) != 0 || len(res0.Items) != 0 {
		t.Fatalf("unexpected initial sync: %+v", res0)
	}

	// Create without lane defaults to "backlog" when no lanes exist.
	it1, err := b.Create(ctx, board.Actor{Handle: "alice"}, board.CreateInput{
		Title:  "Fix: login & auth!",
		Body:   "Users cannot log in.",
		Labels: []string{"bug", "auth:core"},
	})
	if err != nil {
		t.Fatalf("Create(it1) error: %v", err)
	}
	if it1.ID != "1" || it1.LaneID != "backlog" || it1.Author != "alice" {
		t.Fatalf("unexpected it1: %+v", it1)
	}
	expectedFile := filepath.Join(root, "backlog", "1-fix-login-auth.md")
	if _, err := os.Stat(expectedFile); err != nil {
		t.Fatalf("expected file %s to exist: %v", expectedFile, err)
	}

	// Create second item with empty lane uses first discovered lane ("backlog") and non-alnum title -> "item" slug.
	it2, err := b.Create(ctx, board.Actor{AgentID: "coder"}, board.CreateInput{
		Title: "!!!",
	})
	if err != nil {
		t.Fatalf("Create(it2) error: %v", err)
	}
	if it2.ID != "2" || it2.Author != "coder" {
		t.Fatalf("unexpected it2: %+v", it2)
	}
	// Create third item with very long title to test slug truncation and UserID fallback.
	it3, err := b.Create(ctx, board.Actor{UserID: "u-7"}, board.CreateInput{
		Title:  strings.Repeat("verylongword-", 8),
		LaneID: "backlog",
	})
	if err != nil {
		t.Fatalf("Create(it3) error: %v", err)
	}
	if it3.Author != "u-7" {
		t.Fatalf("expected u-7 author, got %q", it3.Author)
	}

	// Comment on it1 before Sync.
	cmt1, err := b.Comment(ctx, board.Actor{Handle: "bob"}, it1.ID, "Please inspect @coder")
	if err != nil {
		t.Fatalf("Comment(1) error: %v", err)
	}
	if cmt1.ID != "c-1" {
		t.Fatalf("expected c-1, got %q", cmt1.ID)
	}

	// Sync detects created items and initial comment.
	res1, err := b.Sync(ctx, res0.Cursor)
	if err != nil {
		t.Fatalf("Sync(1) error: %v", err)
	}
	if !res1.Changed || len(res1.Items) != 3 {
		t.Fatalf("expected 3 items, got %+v", res1)
	}
	var createdCount, commentCount int
	for _, ev := range res1.Events {
		switch ev.Kind {
		case board.EventItemCreated:
			createdCount++
		case board.EventComment:
			commentCount++
			if !strings.Contains(ev.Text, "@coder") {
				t.Fatalf("expected mention preserved in comment event, got %q", ev.Text)
			}
		}
	}
	if createdCount != 3 || commentCount != 1 {
		t.Fatalf("expected 3 created + 1 comment, got %+v", res1.Events)
	}

	// Unchanged sync returns Changed=false.
	resSame, err := b.Sync(ctx, res1.Cursor)
	if err != nil {
		t.Fatalf("Sync(same) error: %v", err)
	}
	if resSame.Changed {
		t.Fatalf("expected Changed=false")
	}

	// Edit title, body, labels on it1.
	newTitle := "Fix login flow"
	newBody := "Updated description"
	newLabels := []string{"p1", "security"}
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

	// Move to same lane is no-op.
	sameMoved, err := b.Move(ctx, board.Actor{}, it1.ID, "backlog")
	if err != nil || sameMoved.LaneID != "backlog" {
		t.Fatalf("Move(same) = %+v, %v", sameMoved, err)
	}

	// Move to new lane "in-progress" atomically moves the .md file.
	moved, err := b.Move(ctx, board.Actor{}, it1.ID, "in-progress")
	if err != nil {
		t.Fatalf("Move(in-progress) error: %v", err)
	}
	if moved.LaneID != "in-progress" {
		t.Fatalf("expected lane in-progress, got %q", moved.LaneID)
	}
	if _, err := os.Stat(expectedFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected old file to be removed, stat err=%v", err)
	}
	movedFile := filepath.Join(root, "in-progress", "1-fix-login-auth.md")
	if _, err := os.Stat(movedFile); err != nil {
		t.Fatalf("expected moved file %s to exist: %v", movedFile, err)
	}

	// Human appends a comment directly to the .md file (without [id:...]) mentioning @reviewer.
	raw, err := os.ReadFile(movedFile)
	if err != nil {
		t.Fatalf("ReadFile() error: %v", err)
	}
	humanAddition := "\n### @human · 2026-12-08T09:00:00Z\n\nLooks great @reviewer!\n"
	if err := os.WriteFile(movedFile, append(raw, []byte(humanAddition)...), 0o600); err != nil {
		t.Fatalf("WriteFile(human comment) error: %v", err)
	}

	// Human also drops a plain markdown file (no frontmatter, # Heading) into "review/",
	// plus a subfolder and hidden file inside "review/" that must be ignored.
	reviewDir := filepath.Join(root, "review")
	if err := os.MkdirAll(filepath.Join(reviewDir, "nested-dir"), 0o755); err != nil {
		t.Fatalf("MkdirAll(nested) error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(reviewDir, ".hidden.md"), []byte("ignore"), 0o600); err != nil {
		t.Fatalf("WriteFile(.hidden.md) error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(reviewDir, "42-human-ticket.md"), []byte("# Human Ticket\n\nBody text.\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(human-ticket) error: %v", err)
	}

	// Sync detects: it1 lane_enter (backlog -> in-progress), human comment on it1, and created item 42.
	res2, err := b.Sync(ctx, resSame.Cursor)
	if err != nil {
		t.Fatalf("Sync(2) error: %v", err)
	}
	var gotMove, gotHumanComment, gotHumanCreate bool
	for _, ev := range res2.Events {
		switch {
		case ev.Kind == board.EventLaneEnter && ev.ItemID == "1" && ev.FromLaneID == "backlog" && ev.LaneID == "in-progress":
			gotMove = true
		case ev.Kind == board.EventComment && ev.ItemID == "1" && ev.Author == "human" && strings.Contains(ev.Text, "@reviewer"):
			gotHumanComment = true
		case ev.Kind == board.EventItemCreated && ev.ItemID == "42" && ev.LaneID == "review" && ev.Text == "Human Ticket":
			gotHumanCreate = true
		}
	}
	if !gotMove || !gotHumanComment || !gotHumanCreate {
		t.Fatalf("missing expected events: move=%v comment=%v create=%v events=%+v", gotMove, gotHumanComment, gotHumanCreate, res2.Events)
	}
}

func TestFormatEdgeCases(t *testing.T) {
	// Frontmatter with multiline labels, branch, review_url, comments, invalid lines, and comment without author.
	raw := `---
# comment in frontmatter
id: 99
title: "Ticket: With Colon"
created: 2026-12-08T08:00:00Z
updated: 2026-12-08T08:10:00Z
author: alice
branch: feat/test
review_url: https://example.com/pr/99
labels:
  - bug
  - 'quoted'
invalid-line-without-colon
---

Some body text.

## Comments

ignored preamble before first h3

### · 2026-12-08T08:15:00Z [id:c-10]

Anonymous comment.

### @nodate

Comment without timestamp.
`
	mod := time.Date(2026, 12, 8, 8, 20, 0, 0, time.UTC)
	doc := parseTicket("b1", "review", "/tmp/99-test.md", []byte(raw), mod)
	if doc.item.ID != "99" || doc.item.Title != "Ticket: With Colon" || doc.branch != "feat/test" || doc.reviewURL != "https://example.com/pr/99" {
		t.Fatalf("unexpected parsed doc: %+v", doc)
	}
	if !slices.Equal(doc.item.Labels, []string{"bug", "quoted"}) {
		t.Fatalf("unexpected labels: %v", doc.item.Labels)
	}
	if len(doc.item.Reviews) != 1 || doc.item.Reviews[0].HeadBranch != "feat/test" {
		t.Fatalf("unexpected reviews: %+v", doc.item.Reviews)
	}
	if len(doc.item.Comments) != 2 || doc.item.Comments[0].ID != "c-10" || doc.item.Comments[0].Author != "" || !doc.item.Comments[1].Created.Equal(mod) {
		t.Fatalf("unexpected comments: %+v", doc.item.Comments)
	}
	if nextCommentID(doc.item.Comments) != "c-11" {
		t.Fatalf("expected next comment c-11, got %q", nextCommentID(doc.item.Comments))
	}

	// Render round-trip preserves branch, review_url, labels, and comments.
	rendered := renderTicket(doc)
	reparsed := parseTicket("b1", "review", "/tmp/99-test.md", rendered, mod)
	if reparsed.branch != doc.branch || reparsed.reviewURL != doc.reviewURL || reparsed.item.Title != doc.item.Title {
		t.Fatalf("round-trip mismatch: %+v vs %+v", reparsed, doc)
	}

	// Unclosed frontmatter falls back to plain markdown with filename stem ID & humanized title.
	unclosed := "---\ntitle: broken\nno closing fence\n"
	doc2 := parseTicket("b1", "backlog", "/tmp/my_plain_note.md", []byte(unclosed), mod)
	if doc2.item.ID != "my_plain_note" || doc2.item.Title != "My Plain Note" {
		t.Fatalf("unexpected unclosed frontmatter parse: %+v", doc2.item)
	}

	// Empty inline list and needsYAMLQuote empty string edge cases.
	if got := parseInlineList("[]"); got != nil {
		t.Fatalf("parseInlineList([]) = %v, want nil", got)
	}
	if !needsYAMLQuote("") {
		t.Fatalf("expected empty string to require YAML quoting")
	}

	// board.yaml edge cases: indented key before any lane item.
	if got := parseBoardYAML([]byte("lanes:\n  name: orphan\n  - todo\n")); len(got) != 1 || got[0].ID != "todo" {
		t.Fatalf("unexpected parseBoardYAML result: %+v", got)
	}

	// decodeSnapshot edge cases.
	if _, ok := decodeSnapshot(map[string]string{snapshotCursorKey: "{bad"}); ok {
		t.Fatalf("expected decodeSnapshot error on invalid JSON")
	}
	snap, ok := decodeSnapshot(map[string]string{snapshotCursorKey: `{}`})
	if !ok || snap.Items == nil {
		t.Fatalf("expected initialized Items map")
	}
}

func TestValidationContextAndIOErrors(t *testing.T) {
	root := t.TempDir()
	b, err := New("md", root)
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
	if _, err := b.Move(canceled, board.Actor{}, "1", "done"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Move(canceled) = %v", err)
	}
	if _, err := b.Comment(canceled, board.Actor{}, "1", "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Comment(canceled) = %v", err)
	}

	ctx := context.Background()
	if _, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "  "}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Create(blank title) = %v", err)
	}
	if _, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "ok", LaneID: "../bad"}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Create(bad lane) = %v", err)
	}
	if _, err := b.Edit(ctx, board.Actor{}, "999", board.EditPatch{}); !errors.Is(err, board.ErrItemNotFound) {
		t.Fatalf("Edit(missing) = %v", err)
	}
	if _, err := b.Move(ctx, board.Actor{}, "999", ".hidden"); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Move(hidden lane) = %v", err)
	}
	if _, err := b.Move(ctx, board.Actor{}, "999", "done"); !errors.Is(err, board.ErrItemNotFound) {
		t.Fatalf("Move(missing) = %v", err)
	}
	if _, err := b.Comment(ctx, board.Actor{}, "999", "   "); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Comment(blank) = %v", err)
	}
	if _, err := b.Comment(ctx, board.Actor{}, "999", "hi"); !errors.Is(err, board.ErrItemNotFound) {
		t.Fatalf("Comment(missing) = %v", err)
	}

	it, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "Item", LaneID: "backlog"})
	if err != nil {
		t.Fatalf("Create() error: %v", err)
	}
	blank := "  "
	if _, err := b.Edit(ctx, board.Actor{}, it.ID, board.EditPatch{Title: &blank}); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("Edit(blank title) = %v", err)
	}

	// Move error: target lane path is a regular file so MkdirAll fails.
	if err := os.WriteFile(filepath.Join(root, "blocked-lane"), []byte("file"), 0o600); err != nil {
		t.Fatalf("WriteFile(blocked-lane) error: %v", err)
	}
	if _, err := b.Move(ctx, board.Actor{}, it.ID, "blocked-lane"); err == nil {
		t.Fatalf("Move(blocked-lane) expected error")
	}

	// Move error: os.Rename fails when destination path is an existing non-empty directory.
	conflictDir := filepath.Join(root, "conflict-lane", "1-item.md")
	if err := os.MkdirAll(conflictDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(conflictDir) error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(conflictDir, "x"), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(conflict child) error: %v", err)
	}
	if _, err := b.Move(ctx, board.Actor{}, it.ID, "conflict-lane"); err == nil {
		t.Fatalf("Move(rename conflict) expected error")
	}
	_ = os.RemoveAll(filepath.Join(root, "conflict-lane"))

	// Write failure on Edit, Comment, Create when lane dir is read-only.
	backlogDir := filepath.Join(root, "backlog")
	if err := os.Chmod(backlogDir, 0o500); err != nil {
		t.Fatalf("Chmod(0500) error: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(backlogDir, 0o755) })

	t2 := "New Title"
	if _, err := b.Edit(ctx, board.Actor{}, it.ID, board.EditPatch{Title: &t2}); err == nil {
		t.Fatalf("Edit(ro) expected error")
	}
	if _, err := b.Comment(ctx, board.Actor{}, it.ID, "hi"); err == nil {
		t.Fatalf("Comment(ro) expected error")
	}
	if _, err := b.Create(ctx, board.Actor{}, board.CreateInput{Title: "Fail", LaneID: "backlog"}); err == nil {
		t.Fatalf("Create(ro lane) expected error")
	}
	if _, err := b.Move(ctx, board.Actor{}, it.ID, "done"); err == nil {
		t.Fatalf("Move(ro source lane) expected error")
	}
	_ = os.Chmod(backlogDir, 0o755)

	// Move write failure: rename succeeds into writable dir? No, make target dir read-only after rename is impossible,
	// instead test Move safefile.Write failure by using a separate board where target lane dir is writable for rename?
	// Wait: on Unix, rename into a dir requires write perm on target dir, so safefile.Write in target dir would also have write perm.
	// What if Create fails MkdirAll on read-only root?
	roRoot := t.TempDir()
	if err := os.Chmod(roRoot, 0o500); err != nil {
		t.Fatalf("Chmod(roRoot) error: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roRoot, 0o755) })
	bRO, _ := New("ro", roRoot)
	if _, err := bRO.Create(ctx, board.Actor{}, board.CreateInput{Title: "Fail Mkdir", LaneID: "todo"}); err == nil {
		t.Fatalf("Create(roRoot) expected error")
	}

	// Scan error: board.yaml is a directory (os.ReadFile fails with non-ErrNotExist).
	badYAMLRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badYAMLRoot, "board.yaml"), 0o755); err != nil {
		t.Fatalf("MkdirAll(board.yaml) error: %v", err)
	}
	bBadYAML, _ := New("by", badYAMLRoot)
	if _, err := bBadYAML.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatalf("Sync(board.yaml is dir) expected error")
	}
	if _, err := bBadYAML.Create(ctx, board.Actor{}, board.CreateInput{Title: "x"}); err == nil {
		t.Fatalf("Create(scan err) expected error")
	}
	if _, err := bBadYAML.Edit(ctx, board.Actor{}, "1", board.EditPatch{}); err == nil {
		t.Fatalf("Edit(scan err) expected error")
	}
	if _, err := bBadYAML.Move(ctx, board.Actor{}, "1", "done"); err == nil {
		t.Fatalf("Move(scan err) expected error")
	}
	if _, err := bBadYAML.Comment(ctx, board.Actor{}, "1", "hi"); err == nil {
		t.Fatalf("Comment(scan err) expected error")
	}

	// Scan error: rootDir is execute-only (board.yaml returns ErrNotExist, os.ReadDir fails with EACCES).
	execOnlyRoot := t.TempDir()
	if err := os.Chmod(execOnlyRoot, 0o100); err != nil {
		t.Fatalf("Chmod(0100) error: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(execOnlyRoot, 0o755) })
	bExecOnly, _ := New("eo", execOnlyRoot)
	if _, err := bExecOnly.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatalf("Sync(exec-only root) expected error")
	}

	// Scan error: unreadable lane directory (ReadDir fails with EACCES).
	noReadRoot := t.TempDir()
	noReadLane := filepath.Join(noReadRoot, "secret")
	if err := os.MkdirAll(noReadLane, 0o755); err != nil {
		t.Fatalf("MkdirAll(secret) error: %v", err)
	}
	if err := os.Chmod(noReadLane, 0o000); err != nil {
		t.Fatalf("Chmod(0000) error: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(noReadLane, 0o755) })
	bNoRead, _ := New("nr", noReadRoot)
	if _, err := bNoRead.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatalf("Sync(unreadable lane) expected error")
	}

	// Scan error: unreadable .md file inside lane (os.ReadFile fails).
	noReadFileRoot := t.TempDir()
	laneDir := filepath.Join(noReadFileRoot, "todo")
	if err := os.MkdirAll(laneDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(todo) error: %v", err)
	}
	secretFile := filepath.Join(laneDir, "1-secret.md")
	if err := os.WriteFile(secretFile, []byte("secret"), 0o000); err != nil {
		t.Fatalf("WriteFile(secret) error: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(secretFile, 0o600) })
	bNoReadFile, _ := New("nrf", noReadFileRoot)
	if _, err := bNoReadFile.Sync(ctx, board.SyncCursor{}); err == nil {
		t.Fatalf("Sync(unreadable file) expected error")
	}
}
