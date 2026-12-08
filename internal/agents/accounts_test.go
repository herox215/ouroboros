package agents

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAccountsBindingAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agents.json")
	s := Open(path)

	// Create custom agent with accounts: trims and deduplicates preserving order.
	made, err := s.Create(Agent{
		Name:     "Coder",
		Accounts: []string{" acc-1 ", "acc-2", "acc-1"},
	}, "pythia")
	if err != nil {
		t.Fatalf("Create with accounts: %v", err)
	}
	if !slices.Equal(made.Accounts, []string{"acc-1", "acc-2"}) {
		t.Fatalf("Accounts = %v, want [acc-1 acc-2]", made.Accounts)
	}

	// Reload from disk.
	got, err := Open(path).Get(made.ID, "pythia")
	if err != nil || !slices.Equal(got.Accounts, []string{"acc-1", "acc-2"}) {
		t.Fatalf("Get after Create: %+v, %v", got, err)
	}

	// Thread agent can hold accounts.
	if err := s.Set(Thread, Agent{Accounts: []string{"acc-1"}}); err != nil {
		t.Fatalf("Set Thread accounts: %v", err)
	}
	if a, err := s.Get(Thread, "pythia"); err != nil || !slices.Equal(a.Accounts, []string{"acc-1"}) {
		t.Fatalf("Thread accounts: %+v, %v", a, err)
	}

	// Archivist cannot be assigned accounts (fail-closed).
	if err := s.Set(Archivist, Agent{Name: "Archivist", Accounts: []string{"acc-1"}}); !errors.Is(err, ErrArchivistAccounts) {
		t.Fatalf("Set Archivist accounts: %v, want ErrArchivistAccounts", err)
	}

	// Reject blank entries and invalid account IDs.
	for _, bad := range [][]string{
		{""},
		{"   "},
		{"acc-1", ""},
		{"bad\nid"},
		{strings.Repeat("a", maxModel+1)},
	} {
		if _, err := s.Create(Agent{Name: "Bad", Accounts: bad}); err == nil {
			t.Fatalf("Create with bad accounts %v succeeded", bad)
		}
	}

	// Corrupt/invalid accounts on disk are rejected by valid().
	if err := os.WriteFile(path, []byte(`{"agents":[
		{"id":"archivist","accounts":["acc-1"]},
		{"id":"thread","accounts":["acc-1","acc-1"]},
		{"id":"agent-0a1b2c3d","name":"Valid","accounts":["acc-1"]}
	]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := s.List("pythia")
	if err != nil || len(list) != 3 || len(list[0].Accounts) != 0 || len(list[1].Accounts) != 0 || !slices.Equal(list[2].Accounts, []string{"acc-1"}) {
		t.Fatalf("List with invalid on-disk accounts: %+v, %v", list, err)
	}
}

func TestUpdateChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agents.json")
	s := Open(path)

	made, err := s.Create(Agent{Name: "Reviewer", Soul: "Strict."})
	if err != nil {
		t.Fatal(err)
	}

	// Nil Accounts leaves agent unchanged.
	if err := s.Update(made.ID, Change{}); err != nil {
		t.Fatalf("Update nil Change: %v", err)
	}
	if err := s.Update("agent-00000000", Change{}); !errors.Is(err, ErrUnknown) {
		t.Fatalf("Update unknown: %v", err)
	}

	// Archivist rejected via Change.
	archAccs := []string{"acc-1"}
	if err := s.Update(Archivist, Change{Accounts: &archAccs}); !errors.Is(err, ErrArchivistAccounts) {
		t.Fatalf("Update Archivist: %v", err)
	}

	// Invalid account ID rejected via Change.
	blank := []string{" "}
	if err := s.Update(made.ID, Change{Accounts: &blank}); err == nil {
		t.Fatal("Update with blank account ID succeeded")
	}

	// Update custom agent preserves Soul and updates Accounts.
	accs := []string{" acc-1 ", "acc-2", "acc-1"}
	if err := s.Update(made.ID, Change{Accounts: &accs}); err != nil {
		t.Fatalf("Update custom: %v", err)
	}
	got, err := s.Get(made.ID, "pythia")
	if err != nil || got.Soul != "Strict." || !slices.Equal(got.Accounts, []string{"acc-1", "acc-2"}) {
		t.Fatalf("Get after Update: %+v, %v", got, err)
	}

	// Update built-in Thread agent creates entry, then clearing returns it to default (removed from file).
	threadAccs := []string{"acc-1"}
	if err := s.Update(Thread, Change{Accounts: &threadAccs}); err != nil {
		t.Fatalf("Update Thread: %v", err)
	}
	if a, err := s.Get(Thread, "pythia"); err != nil || !slices.Equal(a.Accounts, []string{"acc-1"}) {
		t.Fatalf("Thread after Update: %+v, %v", a, err)
	}
	empty := []string{}
	if err := s.Update(Thread, Change{Accounts: &empty}); err != nil {
		t.Fatalf("Clear Thread accounts: %v", err)
	}
	if a, err := s.Get(Thread, "pythia"); err != nil || len(a.Accounts) != 0 {
		t.Fatalf("Thread after clear: %+v, %v", a, err)
	}
}

func TestRemoveAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agents.json")
	s := Open(path)

	// Blank accountID is a safe no-op.
	if err := s.RemoveAccount("   "); err != nil {
		t.Fatalf("RemoveAccount blank: %v", err)
	}

	// Assign accounts to Thread (only account), custom1 (2 accounts), custom2 (no accounts).
	if err := s.Set(Thread, Agent{Accounts: []string{"acc-1"}}); err != nil {
		t.Fatal(err)
	}
	c1, err := s.Create(Agent{Name: "Coder", Accounts: []string{"acc-1", "acc-2"}})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.Create(Agent{Name: "Writer"})
	if err != nil {
		t.Fatal(err)
	}

	if err := s.RemoveAccount(" acc-1 "); err != nil {
		t.Fatalf("RemoveAccount(acc-1): %v", err)
	}

	// Thread should have no accounts and be pruned from file as default.
	if a, err := s.Get(Thread, "pythia"); err != nil || len(a.Accounts) != 0 {
		t.Fatalf("Thread after RemoveAccount: %+v, %v", a, err)
	}
	// Coder keeps acc-2.
	if a, err := s.Get(c1.ID, "pythia"); err != nil || !slices.Equal(a.Accounts, []string{"acc-2"}) {
		t.Fatalf("Coder after RemoveAccount: %+v, %v", a, err)
	}
	// Writer remains untouched.
	if a, err := s.Get(c2.ID, "pythia"); err != nil || len(a.Accounts) != 0 {
		t.Fatalf("Writer after RemoveAccount: %+v, %v", a, err)
	}

	// Remove acc-2 as well; Coder should now have nil Accounts.
	if err := s.RemoveAccount("acc-2"); err != nil {
		t.Fatalf("RemoveAccount(acc-2): %v", err)
	}
	if a, err := s.Get(c1.ID, "pythia"); err != nil || len(a.Accounts) != 0 {
		t.Fatalf("Coder after removing all accounts: %+v, %v", a, err)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), `"thread"`) || strings.Contains(string(b), `"accounts"`) {
		t.Fatalf("agents.json still contains default thread or empty accounts: %s, %v", b, err)
	}
}
