package gui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/config"
	"ouroboros/internal/home"
	"ouroboros/internal/web"
)

// The page is served on the port the configuration names while it is enabled,
// and it stops once the owner turns it off: no restart of the node between.
func TestThePageListens(t *testing.T) {
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{
		Enabled: true, Port: port, User: "owner", Password: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	p := fakeProfile("pythia")
	front := newWebFront(dir, p)
	front.Serve()
	defer front.Close()

	url := fmt.Sprintf("http://127.0.0.1:%d/login", port)
	text := waitFor(t, url, true)
	if !strings.Contains(text, "Sign in") || !strings.Contains(text, "pythia") {
		t.Fatalf("the login page says %q", text)
	}
	// A served page shows the pictures of the thread, and the provider says so:
	// gateway_send_image reaches the profile through it.
	if !front.serves() {
		t.Fatal("a page that listens says it does not serve")
	}

	if err := config.Update(string(dir), func(c *config.Config) error {
		c.Web.Enabled = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, url, false)
	if front.serves() {
		t.Fatal("a page that is off says it serves")
	}
}

// Stop stops the page: the watch it started ends with it, so that a port that
// a new build is to take over is free, and a node that stopped serves nothing.
// A page that is started again afterward listens again.
func TestStopEndsTheWatch(t *testing.T) {
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{
		Enabled: true, Port: port, User: "owner", Password: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	front := newWebFront(dir, fakeProfile("pythia"))
	front.Serve()
	defer front.Close()
	url := fmt.Sprintf("http://127.0.0.1:%d/login", port)
	waitFor(t, url, true)

	front.Close()
	waitFor(t, url, false)
	// The watch would listen again on its next pass if Stop left it running.
	time.Sleep(webWatch + time.Second)
	waitFor(t, url, false)

	front.Serve()
	waitFor(t, url, true)
}

// freePort is a port nothing listens on, for now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// waitFor gets url until it answers or stops answering, within a few seconds,
// and returns what it said.
func waitFor(t *testing.T, url string, up bool) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		res, err := http.Get(url)
		if err == nil {
			text, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if up {
				return string(text)
			}
		} else if !up {
			return ""
		}
		time.Sleep(50 * time.Millisecond)
	}
	if up {
		t.Fatalf("%s does not answer", url)
	}
	t.Fatalf("%s answers still", url)
	return ""
}

// A page that is moved to another port signs nobody out: a cookie is kept for
// the host, not for the port, so a browser that was in stays in.
func TestMovingThePortKeepsTheSession(t *testing.T) {
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	first, second := freePort(t), freePort(t)
	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{
		Enabled: true, Port: first, User: "owner", Password: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	front := newWebFront(dir, fakeProfile("pythia"))
	front.Serve()
	defer front.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", first)
	waitFor(t, base+"/login", true)
	client := stillClient()
	res := signIn(t, client, base, "owner", "correct horse battery")
	cookie := sessionOf(t, res)
	res.Body.Close()
	if cookie == nil {
		t.Fatalf("no session: %d", res.StatusCode)
	}

	if err := config.Update(string(dir), func(c *config.Config) error {
		c.Web.Port = second
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	moved := fmt.Sprintf("http://127.0.0.1:%d", second)
	waitFor(t, moved+"/login", true)
	initial := do(t, client, "GET", moved+"/api/initial", cookie, nil)
	if initial.StatusCode != http.StatusOK {
		t.Fatalf("the page on the new port answers %d to the session of the old one", initial.StatusCode)
	}
	initial.Body.Close()
}

type failingAcceptListener struct {
	err error
}

func (l failingAcceptListener) Accept() (net.Conn, error) { return nil, l.err }
func (l failingAcceptListener) Close() error              { return nil }
func (l failingAcceptListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

func TestServeReconcileWatchReapAndForcedClose(t *testing.T) {
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{
		Enabled: true, Port: port, User: "owner", Password: hash,
	}}); err != nil {
		t.Fatal(err)
	}

	front := newWebFront(dir, fakeProfile("pythia"))

	// reconcile with an already-canceled context returns immediately.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	front.reconcile(cctx)

	// reconcile before Serve() sees !watching and returns without starting a listener.
	front.reconcile(context.Background())
	if front.serves() {
		t.Fatal("reconcile started serving while watch was off")
	}

	// reconcile with unreadable config logs and returns.
	fileAsDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logMu sync.Mutex
	var logs []string
	badFront := newWebFront(home.Dir(fileAsDir), fakeProfile("pythia"))
	badFront.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	badFront.reconcile(context.Background())
	logMu.Lock()
	gotBadCfgLog := len(logs) > 0 && strings.Contains(logs[0], "configuration cannot be read")
	logMu.Unlock()
	if !gotBadCfgLog {
		t.Fatalf("expected bad config log, got %v", logs)
	}

	// Fast watch interval triggers sweep%30 == 0 reap(webIdle) and idempotent Serve().
	oldWatch := webWatchInterval
	webWatchInterval = time.Millisecond
	t.Cleanup(func() { webWatchInterval = oldWatch })

	req := httptest.NewRequest(http.MethodGet, "/api/initial", nil)
	req.Header.Set(clientHeader, strings.Repeat("z", 43))
	idleClient := front.client(httptest.NewRecorder(), req)
	idleClient.mu.Lock()
	idleClient.last = time.Now().Add(-3 * webIdle)
	idleClient.mu.Unlock()

	front.Serve()
	front.Serve() // second Serve() returns immediately while already watching
	defer front.Close()

	base := fmt.Sprintf("http://127.0.0.1:%d/login", port)
	waitFor(t, base, true)

	// Reconcile while already serving the same port is a no-op.
	front.reconcile(context.Background())

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && front.clients.size() != 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if front.clients.size() != 0 {
		t.Fatalf("watch loop did not reap idle client: size = %d", front.clients.size())
	}
	front.Close()

	// Cancel context synchronously during stopServing(false) so reconcile hits the post-stop ctx.Err() check.
	p1, p2 := freePort(t), freePort(t)
	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{
		Enabled: true, Port: p1, User: "owner", Password: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	reqStarted := make(chan struct{})
	shutdownTriggered := make(chan struct{})
	rctx, rcancel := context.WithCancel(context.Background())

	cancelFront := newWebFront(dir, fakeProfile("pythia"))
	cancelFront.handler = http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		close(reqStarted)
		<-shutdownTriggered
		rw.WriteHeader(http.StatusOK)
	})
	cancelFront.mu.Lock()
	cancelFront.ctx = context.Background()
	cancelFront.mu.Unlock()
	cancelFront.reconcile(context.Background())

	cancelFront.mu.Lock()
	cancelFront.srv.RegisterOnShutdown(func() {
		rcancel()
		close(shutdownTriggered)
	})
	cancelFront.mu.Unlock()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", p1))
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-reqStarted

	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{
		Enabled: true, Port: p2, User: "owner", Password: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	cancelFront.reconcile(rctx)
	<-reqDone
	if cancelFront.serves() {
		t.Fatal("cancelFront started new server after ctx was canceled during shutdown")
	}

	// Listen error and non-ErrServerClosed Serve error in reconcile.
	oldListen := listenWeb
	t.Cleanup(func() { listenWeb = oldListen })

	listenErrFront := newWebFront(dir, fakeProfile("pythia"))
	listenErrCh := make(chan string, 4)
	listenErrFront.logf = func(format string, args ...any) {
		select {
		case listenErrCh <- fmt.Sprintf(format, args...):
		default:
		}
	}
	listenErrFront.mu.Lock()
	listenErrFront.ctx = context.Background()
	listenErrFront.mu.Unlock()

	listenWeb = func(string, string) (net.Listener, error) {
		return nil, errors.New("port busy")
	}
	listenErrFront.reconcile(context.Background())
	if msg := <-listenErrCh; !strings.Contains(msg, "is not served") {
		t.Fatalf("unexpected listen error log: %q", msg)
	}

	serveErrCh := make(chan string, 4)
	serveErrFront := newWebFront(dir, fakeProfile("pythia"))
	serveErrFront.logf = func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		if strings.Contains(msg, "accept boom") {
			serveErrCh <- msg
		}
	}
	serveErrFront.mu.Lock()
	serveErrFront.ctx = context.Background()
	serveErrFront.mu.Unlock()
	listenWeb = func(string, string) (net.Listener, error) {
		return failingAcceptListener{err: errors.New("accept boom")}, nil
	}
	serveErrFront.reconcile(context.Background())
	select {
	case <-serveErrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("srv.Serve error was not logged")
	}
	listenWeb = oldListen

	// Forced srv.Close() when an in-flight handler outlives webShutdownGrace.
	oldGrace := webShutdownGrace
	webShutdownGrace = 5 * time.Millisecond
	t.Cleanup(func() { webShutdownGrace = oldGrace })

	hangPort := freePort(t)
	if err := config.Save(string(dir), config.Config{Model: "m", Web: config.Web{
		Enabled: true, Port: hangPort, User: "owner", Password: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	hangFront := newWebFront(dir, fakeProfile("pythia"))
	hangFront.handler = http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		rw.WriteHeader(http.StatusOK)
	})
	hangFront.mu.Lock()
	hangFront.ctx = context.Background()
	hangFront.mu.Unlock()
	hangFront.reconcile(context.Background())

	go func() {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/slow", hangPort))
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-entered
	hangFront.stopServing(true)
	close(release)
}
