package update

import (
	"context"
	"errors"
	"testing"

	"ouroboros/internal/update/updatetest"
)

func TestFailureFormattingAndChanges(t *testing.T) {
	if got := failure("FAIL\touroboros/internal/tui\t0.1s\n"); got != "./internal/tui/" {
		t.Fatalf("pkg-only failure = %q", got)
	}
	if got := failure("--- FAIL: TestOnly (0.00s)\n"); got != "TestOnly" {
		t.Fatalf("test-only failure = %q", got)
	}
	if got := failure("something else\n"); got != "the tests" {
		t.Fatalf("unknown failure = %q", got)
	}

	if _, err := (Updater{}).Changes(context.Background()); !errors.Is(err, ErrNoSource) {
		t.Fatalf("Changes without source = %v", err)
	}
	if _, err := (Updater{Source: t.TempDir()}).Changes(context.Background()); err == nil {
		t.Fatal("Changes outside git repo succeeded")
	}

	repo, _ := updatetest.NewRepo(t, "v1")
	if changed, err := (Updater{Source: repo}).Changes(context.Background()); err != nil || len(changed) != 1 {
		t.Fatalf("initial repo Changes = %v, %v", changed, err)
	}
	updatetest.Change(t, repo, "v2")
	changed, err := (Updater{Source: repo}).Changes(context.Background())
	if err != nil || len(changed) != 2 {
		t.Fatalf("dirty repo Changes = %v, %v", changed, err)
	}
}
