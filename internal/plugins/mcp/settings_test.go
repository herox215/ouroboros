package mcp

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ouroboros/internal/config"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/internal/safefile"
)

// TestSettingsAndService exercises settings listing, setTool (on/off, error
// branches, and concurrent removal before config.Update lock), setEnabled,
// signIn, and logout.
func TestSettingsAndService(t *testing.T) {
	_, httpSrv := newHTTPMCPServer(t)
	dir := home.Dir(t.TempDir())
	ctx := kernel.New().Context()
	m := &manager{ctx: ctx, dir: dir, servers: map[string]*server{}, added: map[string]string{}}
	svc := m.service()
	defer m.close()

	// Corrupt config returns nil from settings and errors from setTool / signIn.
	badPath := filepath.Join(string(dir), "config.json")
	if err := os.WriteFile(badPath, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := svc.Servers(context.Background()); got != nil {
		t.Fatalf("Servers with corrupt config = %v, want nil", got)
	}
	if err := svc.SetTool(context.Background(), "a", "t", true); err == nil {
		t.Fatal("SetTool with corrupt config succeeded")
	}
	if err := svc.SignIn(context.Background(), "a"); err == nil {
		t.Fatal("SignIn with corrupt config succeeded")
	}
	_ = os.Remove(badPath)

	// Configure three servers: disabled, disconnected, and connected with two tools.
	saveServers(t, dir, map[string]config.Server{
		"off":  {Command: "echo", Args: []string{"hi"}, Disabled: true},
		"idle": {URL: httpSrv.URL},
		"live": {URL: httpSrv.URL},
	})

	stLive := m.server("live", config.Server{URL: httpSrv.URL})
	stLive.mu.Lock()
	stLive.status = statusConnected
	stLive.tools = []*mcpsdk.Tool{
		{Name: "a", Description: "tool a\ndetail"},
		{Name: "b", Description: "tool b"},
	}
	stLive.mu.Unlock()
	m.registerTools(stLive, stLive.tools)

	list := svc.Servers(context.Background())
	if len(list) != 3 {
		t.Fatalf("Servers = %+v, want 3 entries", list)
	}

	// setTool error cases: unknown server, disconnected server, unknown tool, turning off the only remaining tool.
	if err := svc.SetTool(context.Background(), "missing", "a", false); err == nil {
		t.Fatal("SetTool on missing server succeeded")
	}
	if err := svc.SetTool(context.Background(), "idle", "a", false); err == nil {
		t.Fatal("SetTool on disconnected server succeeded")
	}
	if err := svc.SetTool(context.Background(), "live", "nonexistent", true); err == nil {
		t.Fatal("SetTool turning on nonexistent tool succeeded")
	}

	// Turn off tool "b" (leaves ["a"]), then turning off "a" must fail as the last tool, then turn "b" back on.
	if err := svc.SetTool(context.Background(), "live", "b", false); err != nil {
		t.Fatalf("SetTool(b, false): %v", err)
	}
	saveServers(t, dir, map[string]config.Server{
		"off":  {Command: "echo", Args: []string{"hi"}, Disabled: true},
		"idle": {URL: httpSrv.URL},
		"live": {URL: httpSrv.URL, Tools: []string{"a"}},
	})
	if err := svc.SetTool(context.Background(), "live", "a", false); err == nil || !strings.Contains(err.Error(), "only tool") {
		t.Fatalf("SetTool(last tool off) = %v, want only-tool error", err)
	}
	if err := svc.SetTool(context.Background(), "live", "b", true); err != nil {
		t.Fatalf("SetTool(b, true): %v", err)
	}

	// Concurrent server removal between m.configured() and config.Update() inside setTool.
	unlock, err := safefile.Lock(filepath.Join(string(dir), "config.json.lock"))
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- svc.SetTool(context.Background(), "live", "b", false)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf := make([]byte, 64<<10)
		n := runtime.Stack(buf, true)
		if strings.Contains(string(buf[:n]), "config.Update") {
			break
		}
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("SetTool did not reach config.Update")
		}
		runtime.Gosched()
	}
	if err := os.WriteFile(badPath, []byte(`{"mcp":{"servers":{}}}`), 0o600); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "no MCP server") {
		t.Fatalf("concurrent removal SetTool = %v, want no MCP server error", err)
	}

	// Restore servers and test setEnabled: missing server, server without state (front end), disable active, enable async.
	saveServers(t, dir, map[string]config.Server{
		"idle": {URL: httpSrv.URL},
		"live": {URL: httpSrv.URL},
	})
	if err := svc.SetServer(context.Background(), "missing", false); err == nil {
		t.Fatal("SetServer on missing server succeeded")
	}
	if err := svc.SetServer(context.Background(), "idle", false); err != nil {
		t.Fatalf("SetServer(idle, false): %v", err)
	}
	if err := svc.SetServer(context.Background(), "live", false); err != nil {
		t.Fatalf("SetServer(live, false): %v", err)
	}
	if err := svc.SetServer(context.Background(), "live", true); err != nil {
		t.Fatalf("SetServer(live, true): %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for stLive.currentStatus() != statusConnected {
		if time.Now().After(deadline) {
			t.Fatalf("async SetServer enable status = %q, want %q", stLive.currentStatus(), statusConnected)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// signIn: missing server and live server.
	oldListen, oldOpen := listen, openBrowser
	t.Cleanup(func() { listen, openBrowser = oldListen, oldOpen })
	listen = func(network, _ string) (net.Listener, error) { return net.Listen(network, "127.0.0.1:0") }
	openBrowser = func(string) {}

	if err := svc.SignIn(context.Background(), "missing"); err == nil {
		t.Fatal("SignIn missing server succeeded")
	}
	if err := svc.SignIn(context.Background(), "live"); err != nil {
		t.Fatalf("SignIn(live): %v", err)
	}

	// logout drops credentials and active connection.
	m.put("live", config.Server{URL: httpSrv.URL}, data{}, stored{Env: map[string]string{"K": "V"}})
	if err := svc.Logout(context.Background(), "live"); err != nil {
		t.Fatalf("Logout(live): %v", err)
	}
	if stLive.currentStatus() != "not connected" {
		t.Fatalf("status after Logout = %q, want not connected", stLive.currentStatus())
	}
}
