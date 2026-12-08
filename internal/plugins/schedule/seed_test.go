package schedule

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	store "ouroboros/internal/schedule"
)

// The scheduler creates the archivist job once, and a job the owner removed
// stays removed.
func TestSeedArchivistOnce(t *testing.T) {
	s, _, _ := fixture(t)
	s.tick(context.Background())
	jobs := s.store.List()
	if len(jobs) != 1 || jobs[0].Name != archivistName || jobs[0].Cron != archivistCron || jobs[0].Ask != "never" || !slices.Equal(jobs[0].Tools, archivistTools) {
		t.Fatalf("seeded jobs: %+v", jobs)
	}
	if err := s.store.Remove(jobs[0].ID); err != nil {
		t.Fatal(err)
	}
	fresh := &scheduler{path: s.path, sessions: s.sessions, now: s.now, limit: time.Hour, active: map[string]bool{}}
	fresh.tick(context.Background())
	if jobs := fresh.store.List(); len(jobs) != 0 {
		t.Fatalf("a removed archivist job came back: %+v", jobs)
	}
}

// An archivist job with a default text from before, with topics or without,
// gets the current one; one whose text the owner changed keeps it.
func TestUpgradeArchivistText(t *testing.T) {
	s, _, _ := fixture(t)
	s.tick(context.Background())
	jobs := s.store.List()
	if len(jobs) != 1 || jobs[0].Text != archivistText {
		t.Fatalf("seeded jobs: %+v", jobs)
	}
	setText := func(id, text string) {
		t.Helper()
		if _, err := s.store.Update(id, func(j *store.Job) error { j.Text = text; return nil }, s.now()); err != nil {
			t.Fatal(err)
		}
	}
	setText(jobs[0].ID, oldArchivistText)
	topical, err := s.store.Create(store.Job{Name: archivistName, Text: topicArchivistText, Cron: archivistCron, Ask: "never"}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	memorial, err := s.store.Create(store.Job{Name: archivistName, Text: memoryArchivistText, Cron: archivistCron, Ask: "never"}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	owned, err := s.store.Create(store.Job{Name: archivistName, Text: "Tidy only the topic work.", Cron: archivistCron, Ask: "never"}, s.now())
	if err != nil {
		t.Fatal(err)
	}
	if topical.Text == archivistText || oldArchivistText == archivistText || memorial.Text == archivistText {
		t.Fatal("the default text did not change")
	}
	s.tick(context.Background())
	for _, j := range s.store.List() {
		want := archivistText
		if j.ID == owned.ID {
			want = owned.Text
		}
		if j.Text != want || j.Cron != archivistCron {
			t.Fatalf("job %s after upgrade: %+v", j.ID, j)
		}
	}
}

func TestSeedMigrateAndUpgradeEdgeCases(t *testing.T) {
	// Missing marker when archivist job already exists alongside another job migrates without duplicating.
	s, _, _ := fixture(t)
	l := &logged{}
	s.log = l.log
	if err := s.open(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Create(store.Job{Name: "Other", Text: "x", Cron: "0 5 * * *"}, s.now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Create(store.Job{Name: archivistName, Text: archivistText, Cron: archivistCron, Ask: "never"}, s.now()); err != nil {
		t.Fatal(err)
	}
	s.seedDefault(s.now())
	if len(s.store.List()) != 2 {
		t.Fatalf("duplicated archivist job: %+v", s.store.List())
	}

	// Marker write failure is reported.
	s2, _, _ := fixture(t)
	l2 := &logged{}
	s2.log = l2.log
	if err := s2.open(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s2.path+".defaults", "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	s2.seedDefault(s2.now())
	if !l2.has("seed") {
		t.Fatalf("expected marker write report, got %q", l2.lines)
	}

	// Store write failures during migrateTools and upgradeDefault are reported.
	s3, _, _ := fixture(t)
	l3 := &logged{}
	s3.log = l3.log
	if err := s3.open(); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.store.Create(store.Job{Name: archivistName, Text: oldArchivistText, Cron: archivistCron, Ask: "never"}, s3.now()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s3.path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s3.path, "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	s3.migrateTools(s3.path+".defaults", s3.now())
	s3.upgradeDefault(s3.now())
	if !l3.has("migrate") || !l3.has("upgrade") {
		t.Fatalf("expected migrate and upgrade reports, got %q", l3.lines)
	}
}
