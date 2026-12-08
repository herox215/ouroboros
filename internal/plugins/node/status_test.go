package node

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/config"
	"ouroboros/internal/daemon"
	"ouroboros/internal/home"
	"ouroboros/internal/session"
	"ouroboros/internal/web"
)

func TestStatusCheckUnitCases(t *testing.T) {
	oldTimeout, oldWait, oldPoll := statusCheckTimeout, statusListenWait, statusWebPoll
	statusCheckTimeout = 150 * time.Millisecond
	statusListenWait = 35 * time.Millisecond
	statusWebPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		statusCheckTimeout, statusListenWait, statusWebPoll = oldTimeout, oldWait, oldPoll
	})

	dir := home.Dir(t.TempDir())
	c := commands(dir, nil)
	ctx := context.Background()

	if err := c.status(ctx, []string{"--invalid"}); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("unknown flag = %v", err)
	}
	if err := c.status(ctx, []string{"--check"}); !errors.Is(err, session.ErrNotRunning) {
		t.Fatalf("stopped --check = %v", err)
	}

	// A process holding the PID lock without serving ouro.sock is reported as
	// not responding.
	hash, err := web.Hash("check-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := dir.SaveConfig(config.Config{
		Name: "stuck-node",
		Web:  config.Web{Enabled: true, Port: 41399, User: "admin", Password: hash},
	}); err != nil {
		t.Fatal(err)
	}
	lock, err := daemon.Hold(filepath.Join(string(dir), "ouro.pid"), 41337)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	if err := c.status(ctx, []string{"--check"}); err == nil || !strings.Contains(err.Error(), "local node is not responding") {
		t.Fatalf("unresponsive socket --check = %v", err)
	}

	// checkWebLogin succeeds on HTTP 200, rejects redirects / non-200 without
	// following them, and fails when the port refuses connections.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()
	if err := checkWebLogin(ctx, okSrv.Listener.Addr().(*net.TCPAddr).Port); err != nil {
		t.Fatalf("checkWebLogin 200 = %v", err)
	}

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusFound)
	}))
	defer redirSrv.Close()
	if err := checkWebLogin(ctx, redirSrv.Listener.Addr().(*net.TCPAddr).Port); err == nil || !strings.Contains(err.Error(), "unexpected HTTP status 302") {
		t.Fatalf("checkWebLogin redirect = %v", err)
	}

	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	closedLn.Close()
	if err := checkWebLogin(ctx, closedPort); err == nil || !strings.Contains(err.Error(), "is not responding") {
		t.Fatalf("checkWebLogin closed port = %v", err)
	}
}
