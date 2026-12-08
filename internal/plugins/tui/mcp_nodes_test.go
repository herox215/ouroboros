package tui

import (
	"context"
	"errors"
	"slices"
	"testing"

	"ouroboros/internal/config"
	"ouroboros/internal/discovery"
	"ouroboros/internal/home"
	"ouroboros/internal/identity"
	"ouroboros/internal/kernel"
	"ouroboros/internal/peers"
	"ouroboros/internal/tui"
	"ouroboros/plugin"
)

type stubFinder struct {
	nodes []discovery.Node
	err   error
}

func (f *stubFinder) Find(context.Context) ([]discovery.Node, error) {
	return f.nodes, f.err
}

// TestMCPBackend covers listing and toggling MCP servers and tools with and
// without an MCP contribution registered in the plugin context.
func TestMCPBackend(t *testing.T) {
	ctx := context.Background()
	k := kernel.New()
	u := &ui{ctx: k.Context()}

	if got, err := u.MCP(ctx); err != nil || got != nil {
		t.Fatalf("without MCP plugin: %+v, %v", got, err)
	}
	if _, err := u.ChangeMCP(ctx, plugin.MCPChange{Server: "docs", On: true}); err == nil || err.Error() != "this build has no MCP servers" {
		t.Fatalf("change without MCP plugin: %v", err)
	}

	var failErr error
	var calls []string
	plugin.Add(k.Context(), plugin.MCP{
		Servers: func(context.Context) []plugin.MCPServer {
			return []plugin.MCPServer{{Name: "docs", Status: "connected"}}
		},
		SetServer: func(_ context.Context, server string, on bool) error {
			calls = append(calls, "server:"+server)
			return failErr
		},
		SetTool: func(_ context.Context, server, tool string, on bool) error {
			calls = append(calls, "tool:"+server+"/"+tool)
			return failErr
		},
	})

	servers, err := u.MCP(ctx)
	if err != nil || len(servers) != 1 || servers[0].Name != "docs" {
		t.Fatalf("servers: %+v, %v", servers, err)
	}

	for _, tc := range []struct {
		change plugin.MCPChange
		want   string
	}{
		{plugin.MCPChange{Server: "docs", On: true}, "saved: server docs on"},
		{plugin.MCPChange{Server: "docs", On: false}, "saved: server docs off"},
		{plugin.MCPChange{Server: "docs", Tool: "search", On: true}, "saved: tool search of docs on"},
		{plugin.MCPChange{Server: "docs", Tool: "search", On: false}, "saved: tool search of docs off"},
	} {
		got, err := u.ChangeMCP(ctx, tc.change)
		if err != nil || got != tc.want {
			t.Fatalf("%+v: got %q, %v (want %q)", tc.change, got, err, tc.want)
		}
	}
	if !slices.Equal(calls, []string{"server:docs", "server:docs", "tool:docs/search", "tool:docs/search"}) {
		t.Fatalf("calls: %v", calls)
	}

	failErr = errors.New("save failed")
	if _, err := u.ChangeMCP(ctx, plugin.MCPChange{Server: "docs", On: true}); !errors.Is(err, failErr) {
		t.Fatalf("expected error %v, got %v", failErr, err)
	}
}

// TestNodesBackend covers listing network peers when no network is configured,
// when discovery fails, and when filtering out the local node itself.
func TestNodesBackend(t *testing.T) {
	ctx := context.Background()
	if _, err := (&ui{}).Nodes(ctx); err == nil || err.Error() != "this node has no network" {
		t.Fatalf("nil network: %v", err)
	}

	dir := home.Dir(t.TempDir())
	id := identity.Generate()
	if err := config.Save(string(dir), config.Config{Name: "alpha", Access: "a1", Model: "gpt-4o", PrivateKey: id.Private()}); err != nil {
		t.Fatal(err)
	}
	owner := plugin.OwnerOf(dir, nil)
	set, err := owner.Settings(nil, nil)
	if err != nil || set.ID == "" {
		t.Fatalf("settings: %+v, %v", set, err)
	}

	finder := &stubFinder{err: errors.New("finder down")}
	u := &ui{
		Owner:   owner,
		network: plugin.NetworkOf(&peers.Network{Finder: finder, Contacts: dir.Contacts()}),
	}
	if _, err := u.Nodes(ctx); err == nil || err.Error() != "finder down" {
		t.Fatalf("finder error: %v", err)
	}

	finder.err = nil
	finder.nodes = []discovery.Node{
		{ID: set.ID, Name: "alpha"},
		{ID: "peer-1", Name: "beta", Model: "gpt-4o"},
	}
	got, err := u.Nodes(ctx)
	want := []tui.PeerInfo{{Name: "beta", ID: "peer-1", Model: "gpt-4o", State: "not connected"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("nodes: got %+v, %v (want %+v)", got, err, want)
	}
}
