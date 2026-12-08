package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ouroboros/internal/config"
	"ouroboros/internal/credentials"
	"ouroboros/internal/home"
)

// TestScreenStatusConnectAllAndLogOutAll exercises the /mcp screen body and
// actions across empty, connected, disabled, needs-auth, failed, and corrupt
// configurations.
func TestScreenStatusConnectAllAndLogOutAll(t *testing.T) {
	_, httpSrv := newHTTPMCPServer(t)
	dir := home.Dir(t.TempDir())
	m := &manager{dir: dir, servers: map[string]*server{}, added: map[string]string{}}
	scr := m.screen()
	defer m.close()

	// Empty configuration message.
	body, err := scr.Body(context.Background())
	if err != nil || !strings.Contains(body, "No MCP server is configured") {
		t.Fatalf("empty screen Body = %q, %v", body, err)
	}

	// Corrupt configuration errors on Body, connectAll, and logOutAll.
	cfgPath := filepath.Join(string(dir), "config.json")
	if err := os.WriteFile(cfgPath, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scr.Body(context.Background()); err == nil {
		t.Fatal("Body with corrupt config succeeded")
	}
	for _, act := range scr.Actions {
		if _, err := act.Run(context.Background()); err == nil {
			t.Fatalf("Action %q with corrupt config succeeded", act.Name)
		}
	}
	_ = os.Remove(cfgPath)

	// Populate servers in various states and render status.
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()

	saveServers(t, dir, map[string]config.Server{
		"live":   {URL: httpSrv.URL},
		"off":    {Command: "echo", Disabled: true},
		"broken": {URL: deadURL},
		"auth":   {URL: "https://example.com/mcp"},
		"fresh":  {URL: httpSrv.URL},
	})

	stLive := m.server("live", config.Server{URL: httpSrv.URL})
	stLive.mu.Lock()
	stLive.status = statusConnected
	stLive.tools = []*mcpsdk.Tool{{Name: "echo"}}
	stLive.mu.Unlock()

	stBroken := m.server("broken", config.Server{URL: deadURL})
	stBroken.set("failed: boom", errors.New("boom"))

	stAuth := m.server("auth", config.Server{URL: "https://example.com/mcp"})
	stAuth.set(statusNeedsAuth, errNeedsSignIn)

	body, err = scr.Body(context.Background())
	if err != nil {
		t.Fatalf("Body: %v", err)
	}
	for _, want := range []string{"1 tools", "disabled", "boom", statusNeedsAuth, "not connected"} {
		if !strings.Contains(body, want) {
			t.Fatalf("Body = %q, missing %q", body, want)
		}
	}
	if _, ok := stBroken.failure(); ok {
		t.Fatal("failed server reported connected")
	}

	// Reconnect and sign in actions (auth removed so interactive does not wait on example.com).
	saveServers(t, dir, map[string]config.Server{
		"live":   {URL: httpSrv.URL},
		"off":    {Command: "echo", Disabled: true},
		"broken": {URL: deadURL},
		"fresh":  {URL: httpSrv.URL},
	})
	out, err := scr.Actions[0].Run(context.Background()) // reconnect
	if err != nil || !strings.Contains(out, "live: 1 tools") || !strings.Contains(out, "broken:") {
		t.Fatalf("reconnect = %q, %v", out, err)
	}
	out, err = scr.Actions[1].Run(context.Background()) // sign in
	if err != nil || !strings.Contains(out, "live: 1 tools") {
		t.Fatalf("sign in = %q, %v", out, err)
	}

	// log out action: one server succeeds, one fails revocation.
	failRevoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusServiceUnavailable)
	}))
	defer failRevoke.Close()
	m.put("broken", config.Server{URL: deadURL}, data{RevocationEndpoint: failRevoke.URL}, stored{AccessToken: "tok"})

	out, err = scr.Actions[2].Run(context.Background()) // log out
	if err != nil || !strings.Contains(out, "live: logged out") || !strings.Contains(out, "broken:") {
		t.Fatalf("log out = %q, %v", out, err)
	}
}

// TestCommandAndParseAddMore exercises all subcommands and error branches of
// ouro mcp, parseAdd edge cases, and setServer edge cases.
func TestCommandAndParseAddMore(t *testing.T) {
	_, httpSrv := newHTTPMCPServer(t)
	dir := home.Dir(t.TempDir())
	m := &manager{dir: dir, servers: map[string]*server{}, added: map[string]string{}}
	cmd := m.command()

	// Usage and unknown command errors.
	for _, args := range [][]string{
		nil,
		{"unknown"},
		{"tools"},
		{"tools", "missing"},
		{"login"},
		{"logout"},
		{"add"},
		{"add", "bad", "-e"},
		{"add", "1bad", "https://example.com/mcp"},
		{"remove"},
		{"remove", "missing"},
		{"enable"},
		{"disable", "missing"},
	} {
		if err := cmd.Run(context.Background(), args); err == nil {
			t.Fatalf("cmd.Run(%v) succeeded, want error", args)
		}
	}

	// parseAdd remaining error branches.
	for _, args := range [][]string{
		{"-e"},
		{"--command"},
		{"https://example.com/mcp", "bad-header"},
	} {
		if _, _, err := parseAdd(args); err == nil {
			t.Fatalf("parseAdd(%v) succeeded, want error", args)
		}
	}

	// setServer when c.MCP != nil and c.MCP.Servers == nil, and when s.Validate fails directly.
	cfgPath := filepath.Join(string(dir), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"mcp":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.setServer("1bad", &config.Server{URL: httpSrv.URL}); err == nil {
		t.Fatal("setServer with invalid name succeeded")
	}
	if err := m.setServer("seed", &config.Server{URL: httpSrv.URL}); err != nil {
		t.Fatalf("setServer with empty mcp object: %v", err)
	}
	_ = os.Remove(cfgPath)

	// add when m.dir is a regular file so setServer fails.
	fileAsDir := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&manager{dir: home.Dir(fileAsDir)}).add([]string{"ok", httpSrv.URL}); err == nil {
		t.Fatal("add on non-directory succeeded")
	}

	// add with secrets (stores credentials), then remove deletes both server config and stored credentials.
	if err := cmd.Run(context.Background(), []string{"add", "withsec", httpSrv.URL, "X-Test: secret"}); err != nil {
		t.Fatalf("add withsec: %v", err)
	}
	if _, err := m.access("withsec"); err != nil {
		t.Fatalf("access after add with header: %v", err)
	}
	if err := cmd.Run(context.Background(), []string{"remove", "withsec"}); err != nil {
		t.Fatalf("remove withsec: %v", err)
	}
	if _, err := m.access("withsec"); !errors.Is(err, credentials.ErrGone) {
		t.Fatalf("credentials after remove = %v, want ErrGone", err)
	}
	_ = os.Remove(cfgPath)

	// add without secrets, then list, tools, login, disable, enable, logout.
	if err := cmd.Run(context.Background(), []string{"add", "live", httpSrv.URL}); err != nil {
		t.Fatalf("add live: %v", err)
	}
	if err := cmd.Run(context.Background(), []string{"list"}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if err := cmd.Run(context.Background(), []string{"tools", "live"}); err != nil {
		t.Fatalf("tools live: %v", err)
	}
	if err := cmd.Run(context.Background(), []string{"login", "live"}); err != nil {
		t.Fatalf("login live: %v", err)
	}
	if err := cmd.Run(context.Background(), []string{"disable", "live"}); err != nil {
		t.Fatalf("disable live: %v", err)
	}
	if err := cmd.Run(context.Background(), []string{"enable", "live"}); err != nil {
		t.Fatalf("enable live: %v", err)
	}
	if err := cmd.Run(context.Background(), []string{"logout", "live"}); err != nil {
		t.Fatalf("logout live: %v", err)
	}

	// tools and login fail on a disabled server.
	saveServers(t, dir, map[string]config.Server{
		"off": {URL: httpSrv.URL, Disabled: true},
	})
	if err := cmd.Run(context.Background(), []string{"tools", "off"}); err == nil {
		t.Fatal("tools on disabled server succeeded")
	}
	if err := cmd.Run(context.Background(), []string{"login", "off"}); err == nil {
		t.Fatal("login on disabled server succeeded")
	}

	// Corrupt config errors for list and one().
	if err := os.WriteFile(cfgPath, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Run(context.Background(), []string{"list"}); err == nil {
		t.Fatal("list with corrupt config succeeded")
	}
	if err := cmd.Run(context.Background(), []string{"tools", "live"}); err == nil {
		t.Fatal("tools with corrupt config succeeded")
	}
}
