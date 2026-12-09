package session_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"ouroboros/internal/assistant"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	sessionplugin "ouroboros/internal/plugins/session"
	"ouroboros/internal/session"
	"ouroboros/internal/worktree"
	"ouroboros/plugin"
)

// The plugin provides the sessions of the node, with the services the other
// plugins contribute, and a client of its socket; it closes the sessions
// when it stops.
func TestPlugin(t *testing.T) {
	dir := home.Dir(t.TempDir())
	type provided struct{ Assistant *assistant.Assistant }
	provider := plugin.NewService("assistant", func(*plugin.Context, struct{}) (provided, error) {
		return provided{assistant.New(nil, assistant.Builder{}, nil)}, nil
	})
	since := time.Date(2026, 10, 17, 3, 0, 0, 0, time.UTC)
	server := plugin.New("server", func(ctx *plugin.Context, _ struct{}) error {
		plugin.Add(ctx, plugin.Services{List: func() []session.ServiceInfo {
			return []session.ServiceInfo{{ID: "s1", Name: "server", Since: since}}
		}})
		return nil
	})
	wt := worktree.New(t.TempDir())
	k := kernel.New()
	if err := k.Start(provider, sessionplugin.Plugin(dir, wt), server); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	s, ok := kernel.Service[*session.Service](k)
	if !ok {
		t.Fatal("no sessions")
	}
	if s.Worktrees != wt {
		t.Fatalf("expected worktree manager wired, got %v", s.Worktrees)
	}
	if client, ok := kernel.Service[plugin.Sessions](k); !ok || client == nil {
		t.Fatal("no client of the socket")
	}
	if s.Workspace != dir.WorkingDir() {
		t.Errorf("workspace %q", s.Workspace)
	}
	// A plugin started after the sessions contributes all the same.
	if list, err := s.Services(context.Background()); err != nil || len(list) != 1 || list[0].ID != "s1" {
		t.Fatalf("services %+v, %v", list, err)
	}
	k.Stop()
	if _, err := s.New(context.Background()); !errors.Is(err, session.ErrStopped) {
		t.Fatalf("a new session after the stop: %v", err)
	}
}
