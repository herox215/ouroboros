package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/config"
	"ouroboros/internal/daemon"
	"ouroboros/internal/home"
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

// The node holds its PID file while it runs, serves its local socket, and gives
// both up when it is told to stop.
func TestRunServesUntilStopped(t *testing.T) {
	dir := configured(t)
	var logBuf bytes.Buffer
	s := testServer(dir)
	s.Local = hello("alpha")
	s.Log = &logBuf
	p, stop := run(t, s)

	if p.PID != os.Getpid() {
		t.Fatalf("process %+v", p)
	}
	if got := get(t, dir.Socket()); got != "hello from alpha" {
		t.Fatalf("socket answered %q", got)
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
	if _, err := os.Stat(dir.Socket()); !os.IsNotExist(err) {
		t.Error("a stopped node should remove its socket")
	}
	id, _ := dir.ID()
	for _, want := range []string{
		fmt.Sprintf("ouroboros %s (alpha) listening on %s → gpt", id, dir.Socket()),
		"stopped",
	} {
		if !strings.Contains(logBuf.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logBuf.String())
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
	_, stop := run(t, s)

	// Server.current keeps tracking live config updates in WebSetup mode and
	// ignores incomplete/unreadable configs.
	cfg, _ := dir.Config()
	now := s.current(cfg)
	if err := config.Update(string(dir), func(c *config.Config) error {
		c.Name = "renamed-setup-node"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := now(); got.Name != "renamed-setup-node" {
		t.Fatalf("current after rename = %+v", got)
	}
	saved, _ := os.ReadFile(filepath.Join(string(dir), "config.json"))
	if err := os.WriteFile(filepath.Join(string(dir), "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := now(); got.Name != "renamed-setup-node" {
		t.Fatalf("current after broken config = %+v", got)
	}
	if err := os.WriteFile(filepath.Join(string(dir), "config.json"), saved, 0o600); err != nil {
		t.Fatal(err)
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

func TestRunLogsBashSandboxMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		want     string
	}{
		{"no network", `{"sandbox":"box"}`, "bash sandbox: box (no network) (node mode: host)"},
		{"network", `{"sandbox":"box","network":true}`, "bash sandbox: box (network) (node mode: host)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := configured(t)
			if err := config.Update(string(dir), func(c *config.Config) error {
				c.Tools = &config.Tools{
					H2A: []config.Entry{
						{Tool: config.AllTools},
						{Tool: "bash", Settings: []byte(tc.settings)},
					},
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var logBuf bytes.Buffer
			s := testServer(dir)
			s.Log = &logBuf
			_, stop := run(t, s)
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logBuf.String(), tc.want) {
				t.Fatalf("log lacks %q:\n%s", tc.want, logBuf.String())
			}
		})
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
	t.Run("unreadable home", func(t *testing.T) {
		if err := testServer(unreadable(t)).Run(context.Background()); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("invalid id", func(t *testing.T) {
		if err := testServer(invalidID(t)).Run(context.Background()); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("already running", func(t *testing.T) {
		s := testServer(configured(t))
		lease, err := daemon.Hold(s.Home.Service().PIDFile, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		if err := s.Run(context.Background()); !errors.Is(err, daemon.ErrRunning) {
			t.Fatalf("got %v", err)
		}
		if _, ok := s.Home.Service().Running(); !ok {
			t.Fatal("the running node lost its file")
		}
	})
	t.Run("socket closed under server", func(t *testing.T) {
		replace(t, &listenUnix, func(network string, laddr *net.UnixAddr) (*net.UnixListener, error) {
			ln, err := net.ListenUnix(network, laddr)
			if err == nil {
				ln.SetUnlinkOnClose(false)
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
