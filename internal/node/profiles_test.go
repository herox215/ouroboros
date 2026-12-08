package node

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"ouroboros/internal/home"
)

// profiled returns the node Terra, with the profile Luna besides, each
// serving its name on the local socket.
func profiled(t *testing.T) (s Server, terra, luna home.Dir) {
	t.Helper()
	terra = configured(t)
	t.Cleanup(func() { os.RemoveAll(string(terra) + "-workspaces") })
	cfg, _ := terra.Config()
	cfg.Name = "Terra"
	terra.SaveConfig(cfg)
	luna, err := terra.AddProfile("Luna")
	if err != nil {
		t.Fatal(err)
	}
	answer := func(dir home.Dir, name string) Server {
		s := testServer(dir)
		s.Local = hello(name)
		return s
	}
	s = answer(terra, "Terra")
	s.Profiles = []Server{answer(luna, "Luna")}
	return s, terra, luna
}

// The profiles of a node share the local socket, routed by ProfileHeader.
func TestProfilesShareTheSocket(t *testing.T) {
	s, terra, luna := profiled(t)
	var stopped atomic.Int32
	s.OnStop = func() { stopped.Add(1) }
	s.Profiles[0].OnStop = func() { stopped.Add(1) }
	_, stop := run(t, s)

	terraID, _ := terra.ID()
	lunaID, _ := luna.ID()

	// The front ends name the profile they are for on the socket.
	if got := get(t, s.Home.Socket()); got != "hello from Terra" {
		t.Fatalf("the first one: %q", got)
	}
	for id, want := range map[string]string{terraID: "hello from Terra", lunaID: "hello from Luna", "0123456789ab": "the node runs no profile 0123456789ab"} {
		req, _ := http.NewRequest(http.MethodGet, "http://ouro/", nil)
		req.Header.Set(ProfileHeader, id)
		resp, err := local(s.Home.Socket()).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 100)
		n, _ := resp.Body.Read(b)
		resp.Body.Close()
		if !strings.Contains(string(b[:n]), want) {
			t.Fatalf("%s: %q", id, b[:n])
		}
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if stopped.Load() != 2 {
		t.Fatalf("%d profiles were told the node stops", stopped.Load())
	}
}

// A profile without a handler for its front ends serves none.
func TestProfileWithoutSocket(t *testing.T) {
	s, _, luna := profiled(t)
	s.Profiles[0].Local = nil
	run(t, s)
	id, _ := luna.ID()
	req, _ := http.NewRequest(http.MethodGet, "http://ouro/", nil)
	req.Header.Set(ProfileHeader, id)
	resp, err := local(s.Home.Socket()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// A node whose profile cannot be run does not start.
func TestProfileThatCannotRun(t *testing.T) {
	for name, spoil := range map[string]func(dir home.Dir){
		"configuration": func(dir home.Dir) { os.WriteFile(filepath.Join(string(dir), "config.json"), []byte("{"), 0o600) },
		"id": func(dir home.Dir) {
			os.WriteFile(filepath.Join(string(dir), "config.json"), []byte(`{"id":"nonsense"}`), 0o600)
		},
	} {
		s, _, luna := profiled(t)
		spoil(luna)
		if err := s.Run(context.Background()); err == nil {
			t.Errorf("a profile without its %s should fail", name)
		}
		if _, ok := s.Home.Service().Running(); ok {
			t.Errorf("a node whose profile has no %s runs", name)
		}
	}
}
