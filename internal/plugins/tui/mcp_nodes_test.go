package tui

import (
	"context"
	"errors"
	"slices"
	"testing"

	"ouroboros/internal/kernel"
	"ouroboros/plugin"
)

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
