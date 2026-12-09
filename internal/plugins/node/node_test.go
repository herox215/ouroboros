package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/board"
	"ouroboros/internal/cli"
	"ouroboros/internal/cli/clitest"
	"ouroboros/internal/config"
	"ouroboros/internal/daemon"
	"ouroboros/internal/history"
	"ouroboros/internal/home"
	"ouroboros/internal/openai/openaitest"
	nodeplugin "ouroboros/internal/plugins/node"
	"ouroboros/internal/session"
	"ouroboros/internal/web"
	"ouroboros/plugin"
)

func TestMain(m *testing.M) { clitest.Main(m) }

func TestServeRequiresConfig(t *testing.T) {
	if _, err := clitest.Run(t, clitest.Settings(t), "", "serve"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("got %v", err)
	}
}

func TestNodeRemovesPIDFileOnShutdown(t *testing.T) {
	s := clitest.Settings(t)
	config.Save(s.Home, clitest.NodeConfig(s))
	ctx, cancel := context.WithCancel(context.Background())
	app, _ := clitest.NewApp(t, s, "")
	done := make(chan error)
	go func() { done <- app.Run(ctx, []string{"serve"}) }()
	pidPath := filepath.Join(s.Home, "ouro.pid")
	if _, ok := daemon.WaitRunning(pidPath, clitest.Patience); !ok {
		t.Fatal("node did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatal("PID file should be removed")
	}
}

// What the node was given to release when it stops is released with it.
func TestServeCallsOnStop(t *testing.T) {
	s := clitest.Settings(t)
	config.Save(s.Home, clitest.NodeConfig(s))
	stopped := make(chan struct{})
	list := clitest.Plugins(s, cli.Terminal{In: strings.NewReader(""), Out: io.Discard})
	for i, p := range list {
		if p.Name == "node" {
			list[i] = nodeplugin.Plugin(home.Dir(s.Home), nodeplugin.Options{
				Log: io.Discard, OnStop: func() { close(stopped) },
			})
		}
	}
	app, err := cli.NewWith(list...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- app.Run(ctx, []string{"serve"}) }()
	if _, ok := daemon.WaitRunning(filepath.Join(s.Home, "ouro.pid"), clitest.Patience); !ok {
		t.Fatal("node did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("OnStop was not called")
	}
}

// A PID file left behind is not a node: the process that got its PID since
// is neither shown as the node nor stopped, and a node starts over the file.
func TestStalePIDFileIsNotANode(t *testing.T) {
	s := clitest.Settings(t)
	config.Save(s.Home, clitest.NodeConfig(s))
	alive := clitest.Bystander(t, s)

	if out, err := clitest.Run(t, s, "", "status"); err != nil || !strings.Contains(out, "not running") {
		t.Fatalf("status: %q, %v", out, err)
	}
	if out, err := clitest.Run(t, s, "", "stop"); err != nil || !strings.Contains(out, "not running") {
		t.Fatalf("stop: %q, %v", out, err)
	}
	if !alive() {
		t.Fatal("stop signalled an unrelated process")
	}

	clitest.StartNode(t, s, clitest.NodeConfig(s))
	if out, _ := clitest.Run(t, s, "", "status"); !strings.Contains(out, "● running") {
		t.Fatalf("status of the node that took the file over: %q", out)
	}
}

func TestNotRunning(t *testing.T) {
	s := clitest.Settings(t)
	for _, cmd := range []string{"status", "stop"} {
		if out, err := clitest.Run(t, s, "", cmd); err != nil || !strings.Contains(out, "not running") {
			t.Fatalf("%s: %q, %v", cmd, out, err)
		}
	}
}

func TestStartRejectsUnknownFlag(t *testing.T) {
	if _, err := clitest.Run(t, clitest.Settings(t), "", "start", "--force"); err == nil {
		t.Fatal("want error")
	}
}

// "ouro start" sets the node up, starts it in the background; "ouro stop" stops it again.
func TestStartAndStop(t *testing.T) {
	s := clitest.Settings(t)
	clitest.Env(t, s)
	t.Cleanup(func() { clitest.Run(t, s, "", "stop") })

	out, err := clitest.Run(t, s, "\n\n"+openaitest.Key+"\n2\nmynode\n", "start")
	id := clitest.NodeID(t, s)
	if err != nil || !strings.Contains(out, "Provider [number, Enter = 1]: ") || !strings.Contains(out, "LLM endpoint") || !strings.Contains(out, "● ouroboros "+id+" (mynode) online → gpt-4o-mini") {
		t.Fatalf("start: %q, %v", out, err)
	}
	if out, err := clitest.Run(t, s, "", "status"); err != nil || !strings.Contains(out, "● running  id="+id+"  name=mynode") {
		t.Fatalf("status: %q, %v", out, err)
	}
	if out, _ := clitest.Run(t, s, "", "start"); !strings.Contains(out, "already running") {
		t.Fatalf("second start: %q", out)
	}
	if out, err := clitest.Run(t, s, "", "stop"); err != nil || !strings.Contains(out, "○ stopped") {
		t.Fatalf("stop: %q, %v", out, err)
	}

	// A node that is set up is asked again only with --setup.
	out, err = clitest.Run(t, s, "\n\nrenamed\n", "start", "--setup")
	if err != nil || !strings.Contains(out, "(renamed) online") {
		t.Fatalf("start --setup: %q, %v", out, err)
	}
}

func TestStartThatFails(t *testing.T) {
	// The setup ends with the input.
	s := clitest.Settings(t)
	if out, err := clitest.Run(t, s, "", "start"); err == nil || strings.Contains(out, "online") || !strings.Contains(err.Error(), "run ouro start in a terminal") {
		t.Fatalf("setup without answers: %q, %v", out, err)
	}
	// A corrupt config cannot start.
	if err := os.WriteFile(filepath.Join(s.Home, "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := clitest.Run(t, s, "", "start"); err == nil || strings.Contains(out, "online") {
		t.Fatalf("corrupt config: %q, %v", out, err)
	}
	// An invalid node ID cannot start.
	if err := os.WriteFile(filepath.Join(s.Home, "config.json"), []byte(`{"base_url":"http://localhost:1","model":"gpt","name":"alpha","id":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := clitest.Run(t, s, "", "start"); err == nil || strings.Contains(out, "online") {
		t.Fatalf("invalid node id: %q, %v", out, err)
	}
}

// A node that cannot be stopped is reported, not taken for stopped.
func TestStopThatFails(t *testing.T) {
	s := clitest.Settings(t)
	clitest.Ghost(t, s)
	if out, err := clitest.Run(t, s, "", "stop"); err == nil || strings.Contains(out, "stopped") {
		t.Fatalf("got %q, %v", out, err)
	}
}

// A node started after one that stopped finds its sessions in the archive:
// the agent goes on with what it remembers, told that ouro started anew.
func TestServeKeepsTheSessions(t *testing.T) {
	s := clitest.Settings(t)
	config.Save(s.Home, clitest.NodeConfig(s))
	n := clitest.Serve(t, s)
	app, _ := clitest.NewApp(t, s, "")
	sessions, _ := cli.Service[plugin.Sessions](app)
	if reply, err := plugin.Await(context.Background(), sessions, "c1", "hello"); err != nil || !strings.Contains(reply, "hello") {
		t.Fatalf("got %q, %v", reply, err)
	}
	if err := n.Stop(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(home.Dir(s.Home).History(), "ouroboros.sqlite")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the session archived: %v, %v", info, err)
	}

	next := clitest.Serve(t, s)
	if list, err := sessions.List(context.Background()); err != nil || len(list) != 1 || list[0].ID != "c1" || list[0].Title != "hello" {
		t.Fatalf("the new node has %+v, %v", list, err)
	}
	reply, err := plugin.Await(context.Background(), sessions, "c1", "and now?")
	if err != nil || !strings.Contains(reply, "turns=3 last=[A note of ouro, which the owner did not write: ouro started anew since the last answer of this conversation, less than a minute ago.") ||
		!strings.HasSuffix(reply, "]\n\nand now?") {
		t.Fatalf("the agent of the new node should remember: %q, %v", reply, err)
	}
	if err := next.Stop(); err != nil {
		t.Fatal(err)
	}

	// Stopped and started, the node goes on with it as well.
	clitest.Serve(t, s)
	past, _, err := sessions.Watch(context.Background(), "c1")
	var asked []string
	for _, e := range past {
		if e.Kind == plugin.SessionMessage {
			asked = append(asked, e.Text)
		}
	}
	if err != nil || !slices.Equal(asked, []string{"hello", "and now?"}) || past[len(past)-1].Kind != plugin.SessionAnswer {
		t.Fatalf("past %+v, %v", past, err)
	}
	if reply, err := plugin.Await(context.Background(), sessions, "c1", "still there?"); err != nil || !strings.Contains(reply, "turns=5 last=[A note of ouro, which the owner did not write: ") {
		t.Fatalf("got %q, %v", reply, err)
	}
}

// A session whose answer was interrupted when the node stopped is told so by
// the node that starts next, and answers without the owner.
func TestServeResumesInterruptedSessions(t *testing.T) {
	s := clitest.Settings(t)
	config.Save(s.Home, clitest.NodeConfig(s))
	n := clitest.Serve(t, s)
	app, _ := clitest.NewApp(t, s, "")
	sessions, _ := cli.Service[plugin.Sessions](app)
	ctx := context.Background()
	if _, err := plugin.Await(ctx, sessions, "c1", "build it"); err != nil {
		t.Fatal(err)
	}
	if err := n.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := history.Open(home.Dir(s.Home).History()).BeginAnswer(history.Owner("c1")); err != nil {
		t.Fatal(err)
	}
	clitest.Serve(t, s)
	watch, cancel := context.WithTimeout(ctx, clitest.Patience)
	defer cancel()
	past, events, err := sessions.Watch(watch, "c1")
	if err != nil {
		t.Fatal(err)
	}
	wentOn := func(e plugin.SessionEvent) bool {
		return e.Kind == plugin.SessionAnswer && strings.HasPrefix(e.Text, "[gpt-4o] turns=3 ") &&
			strings.Contains(e.Text, "[Not from the owner: this answer was stopped in the middle when ouro started anew") &&
			strings.Contains(e.Text, `This chat is "c1" in the history archive.`) &&
			strings.Contains(e.Text, "build it")
	}
	if slices.ContainsFunc(past, wentOn) {
		return
	}
	for e := range events {
		if wentOn(e) {
			return
		}
	}
	t.Fatalf("the session did not go on: %+v", past)
}

// What the plugins do as the node serves runs before it serves, and once
// it stopped, the answers on their way ended.
func TestServeTellsThePlugins(t *testing.T) {
	s := clitest.Settings(t)
	config.Save(s.Home, clitest.NodeConfig(s))
	var mu sync.Mutex
	var told []string
	tell := func(what string) func() {
		return func() {
			mu.Lock()
			defer mu.Unlock()
			told = append(told, what)
		}
	}
	list := append(clitest.Plugins(s, cli.Terminal{In: strings.NewReader(""), Out: io.Discard}),
		plugin.New("serving", func(ctx *plugin.Context, _ struct{}) error {
			plugin.Add(ctx, plugin.Serving{Start: tell("start"), Stop: tell("stop")})
			return nil
		}))
	app, err := cli.NewWith(list...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- app.Run(ctx, []string{"serve"}) }()
	if _, ok := daemon.WaitRunning(filepath.Join(s.Home, "ouro.pid"), clitest.Patience); !ok {
		t.Fatal("node did not start")
	}
	mu.Lock()
	if !slices.Equal(told, []string{"start"}) {
		t.Errorf("while it serves: %v", told)
	}
	mu.Unlock()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(told, []string{"start", "stop"}) {
		t.Errorf("once it stopped: %v", told)
	}
}

func TestWebSetupModeAndStatusCheck(t *testing.T) {
	s := clitest.Settings(t)
	if _, err := clitest.Run(t, s, "", "status", "--check"); !errors.Is(err, session.ErrNotRunning) {
		t.Fatalf("stopped status --check = %v", err)
	}

	// Pick a free loopback port for the Web UI.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	webPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	hash, err := web.Hash("setup-password")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Name: "docker-node",
		Web:  config.Web{Enabled: true, Port: webPort, User: "admin", Password: hash},
	}
	clitest.StartNode(t, s, cfg)

	// Wait until the Web UI reconciler binds webPort and ouro status --check passes.
	var statusOut string
	for deadline := time.Now().Add(clitest.Patience); ; time.Sleep(20 * time.Millisecond) {
		out, checkErr := clitest.Run(t, s, "", "status", "--check")
		if checkErr == nil {
			statusOut = out
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status --check never passed: %v (%q)", checkErr, out)
		}
	}
	if !strings.Contains(statusOut, "name=docker-node") || !strings.Contains(statusOut, "model=(setup)") {
		t.Fatalf("setup status --check output = %q", statusOut)
	}

	// Log in via Web UI, verify pre-setup chat error, sign in to the test
	// OpenAI-compatible provider, select a model, and verify live chat works.
	jar, _ := cookiejar.New(nil)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", webPort)
	client := &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	form := url.Values{"user": {"admin"}, "password": {"setup-password"}}
	loginReq, _ := http.NewRequest(http.MethodPost, baseURL+"/login", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.Header.Set("Origin", baseURL)
	loginResp, err := client.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /login status = %d", loginResp.StatusCode)
	}

	postJSON := func(path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", baseURL)
		req.Header.Set("X-Ouro-Web", "1")
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	if code, raw := postJSON("/api/send", `{"text":"hi"}`); code != http.StatusConflict || !strings.Contains(raw, "no LLM provider and model are configured yet") {
		t.Fatalf("pre-setup /api/send = %d %q", code, raw)
	}

	code, raw := postJSON("/api/login/start", `{"provider":"openai"}`)
	if code != http.StatusOK {
		t.Fatalf("/api/login/start = %d %q", code, raw)
	}
	var started struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(raw), &started); err != nil || started.ID == "" {
		t.Fatalf("login id = %q (%v)", raw, err)
	}

	var accessID string
	for range 20 {
		code, raw = postJSON("/api/login/step", fmt.Sprintf(`{"id":%q}`, started.ID))
		if code != http.StatusOK {
			t.Fatalf("/api/login/step = %d %q", code, raw)
		}
		var step struct {
			Kind   string `json:"kind"`
			Text   string `json:"text"`
			Access struct {
				ID string `json:"id"`
			} `json:"access"`
			Question struct {
				Title string `json:"title"`
			} `json:"question"`
		}
		if err := json.Unmarshal([]byte(raw), &step); err != nil {
			t.Fatal(err)
		}
		switch step.Kind {
		case "ask":
			ans := s.BaseURL
			if strings.Contains(strings.ToLower(step.Question.Title), "key") {
				ans = openaitest.Key
			}
			if c2, r2 := postJSON("/api/login/answer", fmt.Sprintf(`{"id":%q,"answer":%q}`, started.ID, ans)); c2 != http.StatusOK {
				t.Fatalf("/api/login/answer = %d %q", c2, r2)
			}
		case "done":
			accessID = step.Access.ID
		case "failed":
			t.Fatalf("provider login failed: %s", step.Text)
		}
		if accessID != "" {
			break
		}
	}
	if accessID == "" {
		t.Fatal("provider login did not finish")
	}

	if code, raw = postJSON("/api/llm", fmt.Sprintf(`{"scope":"owner","access":%q,"model":"gpt-4o-mini"}`, accessID)); code != http.StatusOK {
		t.Fatalf("/api/llm = %d %q", code, raw)
	}

	if out, err := clitest.Run(t, s, "", "status", "--check"); err != nil || !strings.Contains(out, "model=gpt-4o-mini") {
		t.Fatalf("configured status --check = %q, %v", out, err)
	}
	if code, raw = postJSON("/api/send", `{"text":"hello after setup"}`); code != http.StatusOK {
		t.Fatalf("post-setup /api/send = %d %q", code, raw)
	}

	// Also cover non-web status --check.
	nonWeb := clitest.Settings(t)
	clitest.StartNode(t, nonWeb, clitest.NodeConfig(nonWeb))
	if out, err := clitest.Run(t, nonWeb, "", "status", "--check"); err != nil || !strings.Contains(out, "model=gpt-4o") {
		t.Fatalf("non-web status --check = %q, %v", out, err)
	}
}

func TestBoardSocketMount(t *testing.T) {
	// 1. With board plugin enabled, /boards on ouro.sock serves board.Service.
	s := clitest.Settings(t)
	clitest.StartNode(t, s, clitest.NodeConfig(s))
	client := board.NewHTTPClient(home.Dir(s.Home).Socket())
	ctx := context.Background()
	if _, err := client.SaveBoard(ctx, board.BoardConfig{ID: "local", Name: "Local", Source: board.SourceLocal, ListenMentions: true}); err != nil {
		t.Fatalf("SaveBoard over ouro.sock: %v", err)
	}
	boards, err := client.ListBoards(ctx)
	if err != nil || len(boards) != 1 || boards[0].ID != "local" {
		t.Fatalf("ListBoards over ouro.sock = %+v, %v", boards, err)
	}

	// 2. With board plugin disabled, /boards on ouro.sock returns 404.
	s2 := clitest.Settings(t)
	cfg2 := clitest.NodeConfig(s2)
	cfg2.Plugins = &config.Plugins{Off: []string{"board"}}
	clitest.StartNode(t, s2, cfg2)
	client2 := board.NewHTTPClient(home.Dir(s2.Home).Socket())
	if _, err := client2.ListBoards(ctx); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected 404 with board disabled, got %v", err)
	}
}
