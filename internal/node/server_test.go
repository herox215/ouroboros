package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/a2a"
	"ouroboros/internal/config"
	"ouroboros/internal/daemon"
	"ouroboros/internal/diagnosis"
	"ouroboros/internal/discovery"
	"ouroboros/internal/home"
	"ouroboros/internal/openai"
)

// patience is how long a node may take to come up.
const patience = 5 * time.Second

// run runs the node in the background and waits until it holds its PID file.
// stop ends it and returns what Run returned.
func run(t *testing.T, s Server) (p daemon.Process, stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = s.Run(ctx)
	}()
	stop = func() error {
		cancel()
		<-done
		return err
	}
	t.Cleanup(func() { stop() })
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if p, ok := s.Home.Service().Running(); ok {
			return p, stop
		}
		select {
		case <-done:
			t.Fatalf("the node did not come up: %v", err)
		default:
		}
	}
	t.Fatal("the node did not come up in time")
	return p, stop
}

// freeUDPPort returns a UDP port nobody listens on.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).Port
}

// fetchCard reads the agent card of the node of dir on port, which has to
// prove that it holds the key of dir.
func fetchCard(t *testing.T, dir home.Dir, port int) a2a.AgentCard {
	t.Helper()
	id, err := dir.Identity()
	if err != nil {
		t.Fatal(err)
	}
	card, err := a2a.FetchCard(context.Background(), fmt.Sprintf("https://127.0.0.1:%d/", port), id.Public())
	if err != nil {
		t.Fatalf("agent card: %v", err)
	}
	return card
}

// The node holds its PID file while it runs, serves its card on the port
// recorded there and gives both up when it is told to stop.
func TestRunServesUntilStopped(t *testing.T) {
	dir := configured(t)
	cfg, _ := dir.Config()
	cfg.Tools = &config.Tools{A2A: config.Named("clock", "search")}
	if err := dir.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	s := testServer(dir)
	s.Log = &log
	p, stop := run(t, s)

	if p.PID != os.Getpid() || p.Port == 0 {
		t.Fatalf("process %+v", p)
	}
	got, want := fetchCard(t, dir, p.Port), card(cfg, "test")
	want.URL = fmt.Sprintf("https://127.0.0.1:%d/", p.Port) // where it was asked, filled in by the handler
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("card %+v, want %+v", got, want)
	}
	// The node is called what the configuration says now: a new name and
	// model hold without a restart, and a configuration that cannot be used
	// leaves the node what it was.
	cfg.Name, cfg.Model = "omega", "gpt-5"
	if err := dir.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := fetchCard(t, dir, p.Port); got.Name != "omega" || got.Description != "Ouroboros instance named omega" || got.Skills[0].Description != "Chat with gpt-5" {
		t.Fatalf("the card after a change: %+v", got)
	}
	incomplete := cfg
	incomplete.Name = ""
	if err := dir.SaveConfig(incomplete); err != nil {
		t.Fatal(err)
	}
	if got := fetchCard(t, dir, p.Port); got.Name != "omega" {
		t.Fatalf("the card with an incomplete configuration: %+v", got)
	}
	key, _ := dir.Identity()
	public := key.Public()
	saved, _ := os.ReadFile(filepath.Join(string(dir), "config.json"))
	if err := os.WriteFile(filepath.Join(string(dir), "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := a2a.FetchCard(context.Background(), fmt.Sprintf("https://127.0.0.1:%d/", p.Port), public); err != nil || got.Name != "omega" {
		t.Fatalf("the card with a broken configuration: %+v, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(string(dir), "config.json"), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Name, cfg.Model = "alpha", "gpt"
	if err := dir.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	// The port speaks TLS only, and only as the node of this home: plain HTTP
	// gets no card, and nobody takes it for a node with another key.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", p.Port, a2a.CardPath))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain HTTP was answered with status %d", resp.StatusCode)
	}
	other, _ := configured(t).Identity()
	if _, err := a2a.FetchCard(context.Background(), fmt.Sprintf("https://127.0.0.1:%d/", p.Port), other.Public()); !errors.Is(err, a2a.ErrUnverified) {
		t.Fatalf("asked for a node with another key: %v", err)
	}

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, ok := dir.Service().Running(); ok {
		t.Error("a stopped node should not count as running")
	}
	if _, err := os.Stat(dir.Service().PIDFile); !os.IsNotExist(err) {
		t.Error("a stopped node should remove its PID file")
	}
	if conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port)); err == nil {
		conn.Close()
		t.Error("a stopped node should close its port")
	}
	id, _ := dir.Identity()
	for _, want := range []string{
		fmt.Sprintf("ouroboros %s (alpha) listening on :%d → gpt", id.ID(), p.Port),
		"peers may use the tools: clock, search",
		"GET " + a2a.CardPath,
		"TLS handshake error", // the other key: the client broke off
		"stopped",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, log.String())
		}
	}
}

func TestRunWebSetupModeAndContainerSandboxLog(t *testing.T) {
	dir := home.Dir(t.TempDir())
	if err := config.Save(string(dir), config.Config{
		Name:    "web-setup-node",
		Sandbox: config.SandboxContainer,
		Web:     config.Web{Enabled: true, User: "admin", Password: "argon2id$v=19$m=65536,t=3,p=2$c2FsdHNhbHRzYWx0$a2V5a2V5a2V5"},
	}); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	s := testServer(dir)
	s.Log = &logBuf
	p, stop := run(t, s)

	got := fetchCard(t, dir, p.Port)
	if got.Name != "web-setup-node" || len(got.Skills) != 1 || got.Skills[0].Description != "Chat (LLM setup pending)" {
		t.Fatalf("card in web setup mode = %+v", got)
	}
	// Renaming while still in WebSetup mode updates the live card.
	if err := config.Update(string(dir), func(c *config.Config) error {
		c.Name = "renamed-setup-node"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := fetchCard(t, dir, p.Port); got.Name != "renamed-setup-node" {
		t.Fatalf("card after rename in web setup = %+v", got)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"sandbox: container mode active",
		"web setup (no LLM configured yet)",
	} {
		if !strings.Contains(logBuf.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, logBuf.String())
		}
	}

	// An invalid OURO_SANDBOX environment variable refuses to start.
	t.Setenv("OURO_SANDBOX", "invalid-mode")
	if err := s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid OURO_SANDBOX") {
		t.Fatalf("Run with invalid OURO_SANDBOX = %v", err)
	}
}

// A node whose port is taken serves on a free one and says so wherever it
// tells its port: in the PID file and to those who discover it.
func TestRunFallsBackToFreePort(t *testing.T) {
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	dir := configured(t)
	s := testServer(dir)
	s.HTTPPort = taken.Addr().(*net.TCPAddr).Port
	s.DiscoPort = freeUDPPort(t)
	p, _ := run(t, s)

	if p.Port == 0 || p.Port == s.HTTPPort {
		t.Fatalf("port %d, taken is %d", p.Port, s.HTTPPort)
	}
	if got := fetchCard(t, dir, p.Port); got.Name != "alpha" || got.Version != "test" {
		t.Fatalf("card %+v", got)
	}

	id, _ := dir.Identity()
	for deadline := time.Now().Add(patience); ; {
		nodes, err := discovery.Discover(context.Background(), s.DiscoPort, 100*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) == 1 {
			want := discovery.Node{ID: id.ID(), Name: "alpha", Model: "gpt", Port: p.Port, PublicKey: id.Public(), Host: nodes[0].Host}
			if nodes[0] != want {
				t.Fatalf("discovered %+v, want %+v", nodes[0], want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("discovered %+v", nodes)
		}
	}
}

func TestRunNeedsSetup(t *testing.T) {
	dir := configured(t)
	cfg, _ := dir.Config()
	cfg.Model = ""
	dir.SaveConfig(cfg)
	if err := testServer(dir).Run(context.Background()); !errors.Is(err, config.ErrIncomplete) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(dir.Service().PIDFile); !os.IsNotExist(err) {
		t.Error("a node that did not start should leave no PID file")
	}
}

func TestRunReportsErrors(t *testing.T) {
	// free reports that s, which did not start, left nothing behind.
	free := func(t *testing.T, s Server, port int) {
		t.Helper()
		if _, ok := s.Home.Service().Running(); ok {
			t.Error("a node that did not start should not count as running")
		}
		if _, err := os.Stat(s.Home.Service().PIDFile); !os.IsNotExist(err) {
			t.Error("a node that did not start should leave no PID file")
		}
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			t.Fatalf("a node that did not start should give up its port: %v", err)
		}
		ln.Close()
	}
	// reserved returns a server on a port of its own that is free.
	reserved := func(t *testing.T) (Server, int) {
		t.Helper()
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		ln.Close()
		s := testServer(configured(t))
		s.HTTPPort = ln.Addr().(*net.TCPAddr).Port
		return s, s.HTTPPort
	}

	t.Run("unreadable home", func(t *testing.T) {
		if err := testServer(unreadable(t)).Run(context.Background()); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("invalid identity", func(t *testing.T) {
		if err := testServer(keyless(t)).Run(context.Background()); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("no port", func(t *testing.T) {
		replace(t, &netListen, func(string, string) (net.Listener, error) { return nil, errTest })
		if err := testServer(configured(t)).Run(context.Background()); !errors.Is(err, errTest) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no discovery port", func(t *testing.T) {
		s, port := reserved(t)
		s.DiscoPort = -1
		if err := s.Run(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "discovery: ") {
			t.Fatalf("got %v", err)
		}
		free(t, s, port)
	})
	t.Run("no responder", func(t *testing.T) {
		s, port := reserved(t)
		s.Responder = func(func(string, ...any)) (a2a.Responder, error) { return nil, errTest }
		if err := s.Run(context.Background()); !errors.Is(err, errTest) {
			t.Fatalf("got %v", err)
		}
		free(t, s, port)
	})
	t.Run("already running", func(t *testing.T) {
		s, port := reserved(t)
		lease, err := daemon.Hold(s.Home.Service().PIDFile, 41337)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		if err := s.Run(context.Background()); !errors.Is(err, daemon.ErrRunning) {
			t.Fatalf("got %v", err)
		}
		if p, ok := s.Home.Service().Running(); !ok || p.Port != 41337 {
			t.Fatalf("the running node lost its file: %+v, %v", p, ok)
		}
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			t.Fatalf("a node that did not start should give up its port: %v", err)
		}
		ln.Close()
	})
	t.Run("port lost", func(t *testing.T) {
		// A port that is closed under the node cannot be served.
		replace(t, &netListen, func(network, addr string) (net.Listener, error) {
			ln, err := net.Listen(network, addr)
			if err == nil {
				ln.Close()
			}
			return ln, err
		})
		s := testServer(configured(t))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := s.Run(ctx); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("got %v", err)
		}
		if _, ok := s.Home.Service().Running(); ok {
			t.Error("a node that failed should not count as running")
		}
	})
}

func TestListen(t *testing.T) {
	port := func(ln net.Listener) int { return ln.Addr().(*net.TCPAddr).Port }

	free, err := listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer free.Close()
	if port(free) == 0 {
		t.Fatal("no port")
	}

	// The port asked for is the one that is opened, unless it is taken.
	free.Close()
	asked, err := listen(port(free))
	if err != nil {
		t.Fatal(err)
	}
	defer asked.Close()
	if port(asked) != port(free) {
		t.Fatalf("port %d, asked for %d", port(asked), port(free))
	}
	other, err := listen(port(asked))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if port(other) == 0 || port(other) == port(asked) {
		t.Fatalf("port %d, taken is %d", port(other), port(asked))
	}

	// A port another program holds for IPv4 alone is taken, though IPv6
	// of it would be free.
	v4, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer v4.Close()
	beside, err := listen(port(v4))
	if err != nil {
		t.Fatal(err)
	}
	defer beside.Close()
	if port(beside) == port(v4) {
		t.Fatalf("port %d is held for IPv4 by another", port(v4))
	}
	// A port that is free for IPv4 and then taken falls back too.
	replace(t, &netListen, func(network, addr string) (net.Listener, error) {
		if network == "tcp" && addr != ":0" {
			return nil, errTest
		}
		return net.Listen(network, addr)
	})
	gone, _ := net.Listen("tcp", ":0")
	gone.Close()
	if ln, err := listen(port(gone)); err != nil || port(ln) == port(gone) {
		t.Fatalf("taken after the probe: %v", err)
	} else {
		ln.Close()
	}

	// Where IPv6 of a port opens though another program holds it for IPv4,
	// as on macOS, the port is taken all the same; port 0 needs no probe.
	var opened []string
	replace(t, &netListen, func(network, addr string) (net.Listener, error) {
		opened = append(opened, network+" "+addr)
		if network == "tcp4" {
			return nil, errTest
		}
		return net.Listen(network, addr)
	})
	for _, p := range []int{port(gone), 0} {
		opened = nil
		ln, err := listen(p)
		if err != nil {
			t.Fatal(err)
		}
		ln.Close()
		want := []string{fmt.Sprintf("tcp4 :%d", p), "tcp :0"}
		if p == 0 {
			want = want[1:]
		}
		if port(ln) == p || !slices.Equal(opened, want) {
			t.Errorf("port %d: got %d after %q, want %q", p, port(ln), opened, want)
		}
	}

	// Without any port there is no node.
	replace(t, &netListen, func(string, string) (net.Listener, error) { return nil, errTest })
	for _, p := range []int{0, port(asked)} {
		if _, err := listen(p); !errors.Is(err, errTest) {
			t.Errorf("port %d: got %v", p, err)
		}
	}
}

func TestCard(t *testing.T) {
	got := card(config.Config{Name: "alpha", Model: "gpt"}, "1.2.3")
	if got.Name != "alpha" || got.Version != "1.2.3" || got.ProtocolVersion != a2a.ProtocolVersion {
		t.Fatalf("card %+v", got)
	}
	if got.Description != "Ouroboros instance named alpha" {
		t.Errorf("description %q", got.Description)
	}
	if got := card(config.Config{Name: "alpha", Description: "knows the way"}, ""); got.Description != "knows the way" {
		t.Errorf("description of its own %q", got.Description)
	}
	if len(got.Skills) != 1 || got.Skills[0].ID != "chat" || got.Skills[0].Description != "Chat with gpt" {
		t.Errorf("skills %+v", got.Skills)
	}
}

// A failed answer is kept for the peer to ask about: who, which message and
// the category of the cause. The cause itself is not kept.
func TestKeepFailures(t *testing.T) {
	dir := configured(t)
	var logged bytes.Buffer
	failed := keep(dir.Failures(), log.New(&logged, "", 0))
	const secret = "Incorrect API key provided: sk-live-123"
	failed(a2a.Failure{ID: "AAAA", Peer: "alice", ContextID: "ctx", MessageID: "msg", Err: &openai.APIError{Status: 401, Message: secret}})

	e, ok, err := dir.Failures().Lookup("alice", "AAAA")
	if err != nil || !ok || e.Cause != diagnosis.CauseLLMAuth || e.ContextID != "ctx" || e.MessageID != "msg" || time.Since(e.At) > time.Minute {
		t.Fatalf("kept %+v, %v, %v", e, ok, err)
	}
	if file, _ := os.ReadFile(string(dir) + "/failures.json"); len(file) == 0 || strings.Contains(string(file), "sk-live-123") || strings.Contains(string(file), "API key") {
		t.Fatalf("the cause was written down:\n%s", file)
	}
	if logged.Len() != 0 {
		t.Fatalf("logged %q", logged.String())
	}

	// A failure that cannot be kept is one more line in the log.
	failed = keep(unreadable(t).Failures(), log.New(&logged, "", 0))
	failed(a2a.Failure{ID: "BBBB", Peer: "alice", Err: errTest})
	if !strings.Contains(logged.String(), "error BBBB is not kept") {
		t.Fatalf("logged %q", logged.String())
	}
}

// A connection that sends nothing is closed by the node after headerTime,
// which is ten seconds; and a node whose peers have no tool does not say
// that they have some.
func TestRunClosesConnectionsThatSendNothing(t *testing.T) {
	if headerTime != 10*time.Second {
		t.Fatalf("a connection may take %v for its header", headerTime)
	}
	replace(t, &headerTime, 100*time.Millisecond)
	var log bytes.Buffer
	s := testServer(configured(t))
	s.Log = &log
	p, stop := run(t, s)
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the node kept a connection that sends nothing: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "peers may use the tools") {
		t.Fatalf("a node without tools for peers says:\n%s", log.String())
	}
}
