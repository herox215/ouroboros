package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"ouroboros/internal/config"
	"ouroboros/internal/daemon"
	"ouroboros/internal/home"
	"ouroboros/internal/sandbox"
)

// shutdownTimeout is how long requests that are being answered may take when
// the node stops.
const shutdownTimeout = 5 * time.Second

// Server is a node: it serves the local Unix socket for the owner's front ends
// and holds the PID file while it runs.
type Server struct {
	Home home.Dir
	Log  io.Writer
	// OnStop is called when the node stops, before it has stopped. May be nil.
	OnStop func()
	// Local answers the front ends of the owner on the socket of the node
	// (home.Dir.Socket), which only the user who runs the node can open. May
	// be nil.
	Local http.Handler
	// Profiles are the other profiles of the node that it runs, with what
	// each answers with, see home.Dir.Profiles. Of them, Home, OnStop and
	// Local are used.
	Profiles []Server
}

// Run serves until ctx is done. It opens the local Unix socket, holds the PID
// file, and routes requests by ProfileHeader to each configured profile.
func (s Server) Run(ctx context.Context) error {
	cfg, err := s.Home.Config()
	if err != nil {
		return err
	}
	if !cfg.Servable() {
		return config.ErrIncomplete
	}
	sandboxMode, err := sandbox.Configure(cfg.Sandbox)
	if err != nil {
		return err
	}
	logger := log.New(s.Log, "", log.LstdFlags)
	if sandboxMode == sandbox.ModeContainer {
		logger.Print("sandbox: container mode active (enclosing container provides host isolation; restricted per-command policies fail closed)")
	}
	var agents []*agent
	for _, profile := range append([]Server{s}, s.Profiles...) {
		a, err := profile.agent()
		if err != nil {
			return err
		}
		agents = append(agents, a)
	}
	// A front end names the profile by its ID, see ProfileHeader.
	localHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := agents[0]
		if want := r.Header.Get(ProfileHeader); want != "" {
			i := slices.IndexFunc(agents, func(a *agent) bool { return a.id == want })
			if i < 0 {
				http.Error(w, "the node runs no profile "+want, http.StatusNotFound)
				return
			}
			a = agents[i]
		}
		if a.local == nil {
			http.NotFound(w, r)
			return
		}
		a.local.ServeHTTP(w, r)
	})

	// Held until the node is gone: the lock on the file is what tells other
	// processes that it runs.
	lease, err := daemon.Hold(s.Home.Service().PIDFile, 0)
	if err != nil {
		return err
	}
	// The socket is opened once the PID file is the node's: a socket left
	// behind is none of another node then.
	local, err := listenLocal(s.Home.Socket())
	if err != nil {
		lease.Release()
		return fmt.Errorf("the socket of the node: %w", err)
	}
	// What waits for more on the socket, such as a front end that watches a
	// session, ends when the node stops.
	localCtx, endLocal := context.WithCancel(context.Background())
	defer endLocal()
	localSrv := &http.Server{Handler: localHandler, ErrorLog: logger, BaseContext: func(net.Listener) context.Context { return localCtx }}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		var closing sync.WaitGroup
		for _, a := range agents {
			if a.onStop != nil {
				closing.Go(a.onStop)
			}
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		endLocal()
		localSrv.Shutdown(shutdownCtx)
		closing.Wait()
	}()

	for _, a := range agents {
		cfg := a.now()
		target := cfg.Model
		if target == "" {
			target = "web setup (no LLM configured yet)"
		}
		logger.Printf("ouroboros %s (%s) listening on %s → %s", a.id, cfg.Name, s.Home.Socket(), target)
		if mode := bashSandboxMode(cfg); mode != "" {
			logger.Printf("ouroboros %s (%s) bash sandbox: %s (node mode: %s)", a.id, cfg.Name, mode, sandboxMode)
		}
	}
	if err := localSrv.Serve(local); !errors.Is(err, http.ErrServerClosed) {
		lease.Release()
		return err
	}
	<-stopped
	lease.Release()
	logger.Print("stopped")
	return nil
}

// agent is a profile the node runs: its ID, its local socket handler, and its
// current configuration.
type agent struct {
	id     string
	local  http.Handler // nil for none
	onStop func()
	now    func() config.Config
}

// agent returns the profile of the node that s describes.
func (s Server) agent() (*agent, error) {
	cfg, err := s.Home.Config()
	if err != nil {
		return nil, err
	}
	id, err := s.Home.ID()
	if err != nil {
		return nil, err
	}
	return &agent{id: id, local: s.Local, onStop: s.OnStop, now: s.current(cfg)}, nil
}

// ProfileHeader is the header of a request on the socket of the node that
// names the profile it is for by its ID: the first one without it.
const ProfileHeader = "Ouro-Profile"

// current returns what reads the configuration of the node as it is now.
// One that cannot be read or is not complete does not rename a node that
// runs: the last one that was stays, at first cfg.
func (s Server) current(cfg config.Config) func() config.Config {
	var mu sync.Mutex
	return func() config.Config {
		mu.Lock()
		defer mu.Unlock()
		if now, err := s.Home.Config(); err == nil && (now.Complete() || (!cfg.Complete() && now.Servable())) {
			cfg = now
		}
		return cfg
	}
}

// bashSandboxMode reports the configured bash tool sandbox summary for startup
// logging ("box (network)" / "box (no network)"), or "" when bash runs unsandboxed.
func bashSandboxMode(cfg config.Config) string {
	for _, e := range cfg.OwnerTools() {
		if e.Tool != "bash" || len(e.Settings) == 0 {
			continue
		}
		var s struct {
			Sandbox string `json:"sandbox"`
			Network bool   `json:"network"`
		}
		if json.Unmarshal(e.Settings, &s) == nil && s.Sandbox == "box" {
			if s.Network {
				return "box (network)"
			}
			return "box (no network)"
		}
	}
	return ""
}
