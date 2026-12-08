package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ouroboros/internal/config"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/plugin"
)

func newHTTPMCPServer(t *testing.T) (*mcpsdk.Server, *httptest.Server) {
	t.Helper()
	fake := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "fake", Version: "1"}, nil)
	mcpsdk.AddTool(fake, &mcpsdk.Tool{Name: "echo", Description: "echo text\nsecond line"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, in struct {
			Text string `json:"text,omitempty"`
			Fail bool   `json:"fail,omitempty"`
		}) (*mcpsdk.CallToolResult, any, error) {
			if in.Fail {
				return &mcpsdk.CallToolResult{
					IsError: true,
					Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "tool failed"}},
				}, nil, nil
			}
			return &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echo: " + in.Text}},
			}, nil, nil
		})
	srv := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return fake }, nil))
	t.Cleanup(srv.Close)
	return fake, srv
}

func consoleServicePlugin() plugin.Plugin {
	return plugin.NewService("console", func(_ *plugin.Context, _ struct{}) (struct{ Console *plugin.Console }, error) {
		c := plugin.NewConsole(plugin.Terminal{In: strings.NewReader(""), Out: io.Discard})
		return struct{ Console *plugin.Console }{Console: c}, nil
	})
}

func saveServers(t *testing.T, dir home.Dir, servers map[string]config.Server) {
	t.Helper()
	if err := config.Save(string(dir), config.Config{MCP: &config.MCP{Servers: servers}}); err != nil {
		t.Fatalf("config.Save: %v", err)
	}
}

// TestPluginLifecycle starts the plugin in a kernel, runs its Serving hooks
// with both enabled and disabled servers (and with a corrupt config), runs a
// contributed tool, and stops the kernel.
func TestPluginLifecycle(t *testing.T) {
	_, httpSrv := newHTTPMCPServer(t)
	dir := home.Dir(t.TempDir())
	saveServers(t, dir, map[string]config.Server{
		"live": {URL: httpSrv.URL},
		"off":  {URL: httpSrv.URL, Disabled: true},
	})

	k := kernel.New()
	if err := k.Start(consoleServicePlugin(), Plugin(dir)); err != nil {
		t.Fatalf("kernel.Start: %v", err)
	}
	defer k.Stop()

	servings := plugin.All[plugin.Serving](k.Context())
	if len(servings) != 1 {
		t.Fatalf("servings = %d, want 1", len(servings))
	}
	servings[0].Start()

	tools := plugin.All[plugin.Tool](k.Context())
	if len(tools) != 1 || tools[0].Name != "live__echo" {
		t.Fatalf("tools = %v, want [live__echo]", tools)
	}
	out, err := tools[0].Run(context.Background(), json.RawMessage(`{"text":"hello"}`))
	if err != nil || out != "echo: hello" {
		t.Fatalf("tool.Run = %q, %v", out, err)
	}

	// Corrupt config makes start() return early without panicking.
	badDir := home.Dir(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(badDir), "config.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	mBad := &manager{dir: badDir, servers: map[string]*server{}, added: map[string]string{}}
	mBad.start()

	servings[0].Stop()
}

// TestConnectBranches exercises disabled, invalid, oauth-error, connect-error,
// listTools-error, reconnect replacing an active session/program, and tool list
// change notifications.
func TestConnectBranches(t *testing.T) {
	dir := home.Dir(t.TempDir())
	ctx := kernel.New().Context()
	m := &manager{ctx: ctx, dir: dir, servers: map[string]*server{}, added: map[string]string{}}

	// 1. Disabled server.
	stDisabled := m.server("off", config.Server{URL: "https://example.com/mcp", Disabled: true})
	if _, err := m.connect(context.Background(), stDisabled, signIn{}); err == nil {
		t.Fatal("disabled server connected")
	}

	// 2. Invalid server config.
	stInvalid := m.server("1bad", config.Server{})
	if _, err := m.connect(context.Background(), stInvalid, signIn{}); err == nil {
		t.Fatal("invalid server connected")
	}

	// 3. Corrupt credentials.json makes m.transport -> m.oauth fail.
	badCredDir := home.Dir(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(badCredDir), "credentials.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	mBadCred := &manager{dir: badCredDir, servers: map[string]*server{}, added: map[string]string{}}
	stBadCred := mBadCred.server("jira", config.Server{URL: "https://example.com/mcp"})
	if _, err := mBadCred.connect(context.Background(), stBadCred, signIn{}); err == nil {
		t.Fatal("corrupt credentials connected")
	}

	// 4. client.Connect fails on a program that exits right away (prog != nil in discard).
	stBadProg := m.server("badprog", config.Server{Command: "false"})
	if _, err := m.connect(context.Background(), stBadProg, signIn{}); err == nil {
		t.Fatal("failing program connected")
	}

	// 5. client.Connect succeeds, then listTools fails (session != nil in discard).
	fakeForFail, baseSrv := newHTTPMCPServer(t)
	_ = fakeForFail
	var failTools atomic.Bool
	failTools.Store(true)
	listFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if failTools.Load() && strings.Contains(string(body), `"tools/list"`) {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		baseSrv.Config.Handler.ServeHTTP(w, r)
	}))
	defer listFailSrv.Close()

	stListFail := m.server("listfail", config.Server{URL: listFailSrv.URL})
	if _, err := m.connect(context.Background(), stListFail, signIn{}); err == nil {
		t.Fatal("listTools failure was ignored")
	}

	// 6. Connect succeeds, then reconnects on the same server (closing oldSession),
	// and ToolListChangedHandler triggers refresh.
	failTools.Store(false)
	if _, err := m.connect(context.Background(), stListFail, signIn{}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Trigger ToolListChangedHandler by adding a tool to fakeForFail.
	mcpsdk.AddTool(fakeForFail, &mcpsdk.Tool{Name: "extra", Description: "extra tool"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, _ struct{}) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{}, nil, nil
		})
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, count := stListFail.snapshot()
		if count == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("refresh did not pick up added tool; count = %d", count)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Reconnect while connected to close oldSession.
	if _, err := m.connect(context.Background(), stListFail, signIn{}); err != nil {
		t.Fatalf("reconnect: %v", err)
	}

	// Refresh when listTools fails, and refresh when session is nil.
	failTools.Store(true)
	m.refresh(context.Background(), stListFail)
	stListFail.drop()
	m.refresh(context.Background(), stListFail)

	// 7. Reconnect a stdio server while already connected so oldProgram != nil is ended.
	if runtime.GOOS != "windows" {
		stStdio := m.server("helper", config.Server{
			Command: os.Args[0],
			Args:    []string{"-test.run=^TestStdioServer$", "-test.timeout=60s"},
			Env:     map[string]string{"OURO_MCP_HELPER": "1"},
		})
		if _, err := m.connect(context.Background(), stStdio, signIn{}); err != nil {
			t.Fatalf("stdio connect 1: %v", err)
		}
		if _, err := m.connect(context.Background(), stStdio, signIn{}); err != nil {
			t.Fatalf("stdio connect 2: %v", err)
		}
		stStdio.drop()
	}
}

// TestHeadersExpandAndSecrets exercises header expansion, headerRoundTrip,
// expand edge cases, and secrets loading.
func TestHeadersExpandAndSecrets(t *testing.T) {
	t.Setenv("FROM_OS_ENV", "os-val")
	if got := expand("plain", nil); got != "plain" {
		t.Fatalf("expand plain = %q", got)
	}
	if got := expand("${UNCLOSED", nil); got != "${UNCLOSED" {
		t.Fatalf("expand unclosed = %q", got)
	}
	if got := expand(" ${SECRET_KEY} ", map[string]string{"SECRET_KEY": "sec-val"}); got != "sec-val" {
		t.Fatalf("expand secret = %q", got)
	}
	if got := expand("${FROM_OS_ENV}", map[string]string{}); got != "os-val" {
		t.Fatalf("expand env = %q", got)
	}

	// headerRoundTrip sets missing headers and keeps existing ones.
	var gotAuth, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Custom")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rt := &headerRoundTrip{
		base:    http.DefaultTransport,
		headers: map[string]string{"Authorization": "Bearer default", "X-Custom": "added"},
	}
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer existing")
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer existing" || gotCustom != "added" {
		t.Fatalf("headers = %q, %q", gotAuth, gotCustom)
	}

	// secrets: Env + Headers merged, and corrupt secret JSON returns nil.
	dir := home.Dir(t.TempDir())
	m := &manager{dir: dir, servers: map[string]*server{}, added: map[string]string{}}
	m.put("jira", config.Server{URL: srv.URL}, data{}, stored{
		Env:     map[string]string{"E": "1"},
		Headers: map[string]string{"H": "2"},
	})
	sec := m.secrets("jira")
	if sec["E"] != "1" || sec["H"] != "2" {
		t.Fatalf("secrets = %v", sec)
	}

	// Transport merges expanded headers for URL servers.
	st := &server{name: "jira", cfg: config.Server{URL: srv.URL, Headers: map[string]string{"X-Token": "${H}"}}}
	if _, _, err := m.transport(context.Background(), st, signIn{}); err != nil {
		t.Fatalf("transport: %v", err)
	}

	// Corrupt secret JSON in credentials.json.
	badDir := home.Dir(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(badDir), "credentials.json"),
		[]byte(`{"accesses":[{"id":"1","provider":"mcp:jira","secret":"not-an-object"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mBad := &manager{dir: badDir}
	if got := mBad.secrets("jira"); got != nil {
		t.Fatalf("corrupt secrets = %v, want nil", got)
	}
}

// TestRegisterToolsCollisionAndSchema registers tools with colliding sanitized
// names and an explicit InputSchema, and checks uniqToolName fallback when all
// 8 hashes are taken.
func TestRegisterToolsCollisionAndSchema(t *testing.T) {
	ctx := kernel.New().Context()
	m := &manager{ctx: ctx, dir: home.Dir(t.TempDir()), servers: map[string]*server{}, added: map[string]string{}}
	st := &server{name: "srv"}
	m.registerTools(st, []*mcpsdk.Tool{
		{Name: "read.file", InputSchema: map[string]any{"type": "object"}},
		{Name: "read_file", InputSchema: map[string]any{"type": "object"}},
		{Name: "other"},
	})
	// Re-registering with another server's tool already in m.added ensures the
	// cross-server branch of the loop in registerTools is also exercised.
	other := &server{name: "other"}
	m.registerTools(other, []*mcpsdk.Tool{{Name: "ping"}})
	m.registerTools(st, []*mcpsdk.Tool{{Name: "read.file"}})

	if got := len(plugin.All[plugin.Tool](ctx)); got != 2 {
		t.Fatalf("tools = %d, want 2", got)
	}

	// Exhaust all 8 digest candidates in uniqToolName so it returns base.
	taken := map[string]string{}
	base := toolName("s", "t")
	digest := sha256.Sum256([]byte("s/t"))
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("%s_%x", base, binary.BigEndian.Uint32(digest[:4]))
		taken[name] = "other"
		digest = sha256.Sum256(digest[:])
	}
	if got := uniqToolName("s", "t", taken); got != base {
		t.Fatalf("uniqToolName exhausted = %q, want %q", got, base)
	}
}

// TestCallSessionAndFormat exercises call error paths, session reload when
// config.Tools changes or connect fails or drops concurrently, format content
// variants, and authStatus classification.
func TestCallSessionAndFormat(t *testing.T) {
	fake, httpSrv := newHTTPMCPServer(t)
	mcpsdk.AddTool(fake, &mcpsdk.Tool{Name: "second", Description: "second"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, _ struct{}) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "ok"}}}, nil, nil
		})

	dir := home.Dir(t.TempDir())
	ctx := kernel.New().Context()
	m := &manager{ctx: ctx, dir: dir, servers: map[string]*server{}, added: map[string]string{}, items: map[string]*plugin.Item{}}
	st := m.server("fake", config.Server{URL: httpSrv.URL})
	configured(t, dir, "fake", st.cfg)
	defer m.close()

	// Invalid JSON arguments.
	if _, err := m.call(context.Background(), st, "echo", json.RawMessage(`{bad`)); err == nil {
		t.Fatal("invalid JSON arguments succeeded")
	}

	// Normal call connects on demand via m.session.
	if out, err := m.call(context.Background(), st, "echo", json.RawMessage(`null`)); err != nil || out != "echo:" {
		t.Fatalf("call null = %q, %v", out, err)
	}

	// Updating Tools in config.json while session is open causes m.session to re-register tools.
	saveServers(t, dir, map[string]config.Server{
		"fake": {URL: httpSrv.URL, Tools: []string{"echo"}},
	})
	if _, err := m.call(context.Background(), st, "echo", json.RawMessage(`{"text":"x"}`)); err != nil {
		t.Fatalf("call after tools update: %v", err)
	}
	if got := len(plugin.All[plugin.Tool](ctx)); got != 1 {
		t.Fatalf("registered tools after filter = %d, want 1", got)
	}

	// Tool returning IsError = true.
	if _, err := m.call(context.Background(), st, "echo", json.RawMessage(`{"fail":true}`)); err == nil || err.Error() != "tool failed" {
		t.Fatalf("IsError call = %v, want tool failed", err)
	}

	// Reconnect session, then pass an already-cancelled context to CallTool to hit ctx.Err() != nil.
	if _, err := m.call(context.Background(), st, "echo", json.RawMessage(`{"text":"warm"}`)); err != nil {
		t.Fatalf("warm call: %v", err)
	}
	callCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.call(callCtx, st, "echo", json.RawMessage(`{"text":"x"}`)); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled call = %v, want context.Canceled", err)
	}

	// Session failure when server is unreachable (m.connect fails inside m.session, and m.call propagates m.session error).
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadSrv.Close()
	stDead := m.server("dead", config.Server{URL: deadSrv.URL})
	saveServers(t, dir, map[string]config.Server{
		"fake": {URL: httpSrv.URL, Tools: []string{"echo"}},
		"dead": stDead.cfg,
	})
	if _, err := m.call(context.Background(), stDead, "echo", nil); err == nil {
		t.Fatal("unreachable server call succeeded")
	}

	// Corrupt config.json makes m.session fail at m.configured().
	badDir := home.Dir(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(badDir), "config.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	mBad := &manager{dir: badDir, servers: map[string]*server{}, added: map[string]string{}}
	if _, err := mBad.session(context.Background(), &server{name: "fake"}); err == nil {
		t.Fatal("corrupt config session succeeded")
	}

	// Concurrent st.drop() while m.connect finishes inside m.session hits st.session == nil check.
	dirDrop := home.Dir(t.TempDir())
	ctxDrop := kernel.New().Context()
	mDrop := &manager{ctx: ctxDrop, dir: dirDrop, servers: map[string]*server{}, added: map[string]string{}}
	stDrop := mDrop.server("fake", config.Server{URL: httpSrv.URL})
	configured(t, dirDrop, "fake", stDrop.cfg)

	mDrop.mu.Lock()
	errCh := make(chan error, 1)
	go func() {
		_, err := mDrop.session(context.Background(), stDrop)
		errCh <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for stDrop.currentStatus() != statusConnected {
		if time.Now().After(deadline) {
			mDrop.mu.Unlock()
			t.Fatal("session connect did not reach statusConnected")
		}
		runtime.Gosched()
	}
	stDrop.drop()
	mDrop.mu.Unlock()
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "is not connected") {
		t.Fatalf("dropped session err = %v, want 'is not connected'", err)
	}

	// format: empty result and all content types + StructuredContent.
	if got := format(&mcpsdk.CallToolResult{}); got != "the tool returned nothing" {
		t.Fatalf("empty format = %q", got)
	}
	full := format(&mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{
			&mcpsdk.TextContent{Text: "  hi  "},
			&mcpsdk.ImageContent{MIMEType: "image/png", Data: []byte("123")},
			&mcpsdk.AudioContent{MIMEType: "audio/wav", Data: []byte("45")},
			&mcpsdk.ResourceLink{URI: "file:///a"},
			&mcpsdk.EmbeddedResource{Resource: &mcpsdk.ResourceContents{Text: "embedded"}},
		},
		StructuredContent: map[string]any{"ok": true},
	})
	for _, want := range []string{"hi", "image/png", "audio/wav", "file:///a", "embedded", `"ok":true`} {
		if !strings.Contains(full, want) {
			t.Fatalf("format = %q, missing %q", full, want)
		}
	}

	// authStatus: 401/oauth strings and plain failure.
	if got := authStatus(errors.New("HTTP 401 Unauthorized")); got != statusNeedsAuth {
		t.Fatalf("authStatus(401) = %q", got)
	}
	if got := authStatus(errors.New("connection refused")); got != "failed: connection refused" {
		t.Fatalf("authStatus(refused) = %q", got)
	}
}
