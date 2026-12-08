package node

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// local is a client of the socket at path. A node holds its PID file before
// it listens on its socket: a socket that does not answer yet is tried again
// for a while.
func local(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		for deadline := time.Now().Add(patience); ; time.Sleep(5 * time.Millisecond) {
			var d net.Dialer
			conn, err := d.DialContext(ctx, "unix", path)
			if err == nil || time.Now().After(deadline) {
				return conn, err
			}
		}
	}}}
}

// get asks the socket at path for what it serves.
func get(t *testing.T, path string) string {
	t.Helper()
	resp, err := local(path).Get("http://ouro/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// hello serves "hello from " and name.
func hello(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hello from "+name) })
}

// The node serves its front ends on a socket only its user can open, which
// is gone when the node stops; one without a handler for it serves nothing.
func TestRunServesTheSocket(t *testing.T) {
	dir := configured(t)
	s := testServer(dir)
	s.Local = hello("the node")
	_, stop := run(t, s)
	path := dir.Socket()
	if got := get(t, path); got != "hello from the node" {
		t.Fatalf("got %q", got)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket %v, %v", info, err)
	}
	if dirInfo, err := os.Stat(filepath.Dir(path)); err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("directory %v, %v", dirInfo, err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the socket should be gone: %v", err)
	}

	s.Local = nil
	run(t, s)
	if got := get(t, path); !strings.Contains(got, "404") {
		t.Fatalf("got %q", got)
	}
}

// A socket that cannot be opened keeps the node from starting, and leaves
// nothing behind.
func TestRunWithoutSocket(t *testing.T) {
	dir := configured(t)
	// Something that is no socket is in the way, and is not removed.
	if err := os.MkdirAll(filepath.Join(dir.Socket(), "full"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := testServer(dir)
	if err := s.Run(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "the socket of the node: ") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(dir.Service().PIDFile); !os.IsNotExist(err) {
		t.Fatal("a node that did not start should leave no PID file")
	}
}

// The directory of the socket is the user's alone.
func TestListenLocal(t *testing.T) {
	base := t.TempDir()
	// One that is too open is closed.
	open := filepath.Join(base, "open")
	os.Mkdir(open, 0o755)
	ln, err := listenLocal(filepath.Join(open, "s"))
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if info, _ := os.Stat(open); info.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", info.Mode())
	}
	// A link to a directory is none of the user's own.
	link := filepath.Join(base, "link")
	os.Symlink(open, link)
	if _, err := listenLocal(filepath.Join(link, "s")); err == nil || !strings.Contains(err.Error(), "is not a directory of this user") {
		t.Fatalf("a link: %v", err)
	}
	// A file is in the way of the directory.
	file := filepath.Join(base, "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := listenLocal(filepath.Join(file, "dir", "s")); err == nil {
		t.Fatal("a file in the way")
	}
	// A path too long for a socket.
	if _, err := listenLocal(filepath.Join(open, strings.Repeat("s", 120))); err == nil {
		t.Fatal("a path too long")
	}
	// A socket whose mode cannot be set is given up.
	replace(t, &chmod, func(string, os.FileMode) error { return errTest })
	if _, err := listenLocal(filepath.Join(open, "s")); !errors.Is(err, errTest) {
		t.Fatalf("got %v", err)
	}
}
