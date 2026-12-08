package config

import (
	"slices"
	"strings"
	"testing"
)

// TestMCPServers: a configuration without MCP has no servers, and MCPServerNames
// lists the configured names in sorted order.
func TestMCPServers(t *testing.T) {
	var empty Config
	if got := empty.MCPServers(); got != nil {
		t.Fatalf("empty MCPServers = %v, want nil", got)
	}
	if got := empty.MCPServerNames(); len(got) != 0 {
		t.Fatalf("empty MCPServerNames = %v, want empty", got)
	}
	cfg := Config{MCP: &MCP{Servers: map[string]Server{
		"zeta":  {Command: "zeta"},
		"alpha": {URL: "https://example.com/mcp"},
	}}}
	if got := cfg.MCPServerNames(); !slices.Equal(got, []string{"alpha", "zeta"}) {
		t.Fatalf("MCPServerNames = %v, want [alpha zeta]", got)
	}
}

// TestMCPValidateClient: a pre-registered OAuth client belongs to a remote
// server, and its secret is no secret without the client it belongs to.
func TestMCPValidateClient(t *testing.T) {
	for _, tt := range []struct {
		name       string
		serverName string
		server     Server
		want       string // what the error has to say, "" for no error
	}{
		{"a URL with a client and its secret", "jira", Server{URL: "https://example.com/mcp", ClientID: "id", ClientSecret: "secret"}, ""},
		{"a public client", "jira", Server{URL: "https://example.com/mcp", ClientID: "id"}, ""},
		{"http to localhost", "local", Server{URL: "http://localhost:8080/mcp"}, ""},
		{"http to 127.0.0.1", "loop", Server{URL: "http://127.0.0.1:8080/mcp"}, ""},
		{"a plain program", "prog", Server{Command: "server", Args: []string{"--stdio"}}, ""},
		{"an invalid server name", "1bad", Server{Command: "server"}, "is no name of a server"},
		{"a secret without an id", "jira", Server{URL: "https://example.com/mcp", ClientSecret: "secret"}, "client secret without a client id"},
		{"both url and command", "jira", Server{URL: "https://example.com/mcp", Command: "server"}, "both a url and a command"},
		{"neither url nor command", "jira", Server{}, "neither a url nor a command"},
		{"a program with headers", "jira", Server{Command: "server", Headers: map[string]string{"X-Key": "v"}}, "takes no headers"},
		{"a program with a client", "jira", Server{Command: "server", ClientID: "id", ClientSecret: "secret"}, "has no OAuth client"},
		{"a program with a client id alone", "jira", Server{Command: "server", ClientID: "id"}, "has no OAuth client"},
		{"a malformed URL", "jira", Server{URL: "://bad"}, "is no URL"},
		{"a URL without a host", "jira", Server{URL: "https://"}, "is no URL"},
		{"http to a remote host", "jira", Server{URL: "http://example.com/mcp"}, "has to be https"},
		{"a URL with args", "jira", Server{URL: "https://example.com/mcp", Args: []string{"--x"}}, "takes no args and no env"},
		{"a URL with env", "jira", Server{URL: "https://example.com/mcp", Env: map[string]string{"K": "V"}}, "takes no args and no env"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.server.Validate(tt.serverName)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate = %v, want one that says %q", err, tt.want)
			}
		})
	}
}
