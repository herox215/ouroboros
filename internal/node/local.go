// Package node is the node of this host: Server runs it, Local controls the
// one that runs in the background.
//
// The node runs as its own process ("ouro serve", started by Local.Start).
// Other processes, such as the terminal UI, find it through the PID file in
// its home directory, which also records its port.
package node

import (
	"os"
	"path/filepath"

	"ouroboros/internal/config"
	"ouroboros/internal/daemon"
	"ouroboros/internal/home"
)

// ServeCommand is the argument that makes the binary run a Server.
const ServeCommand = "serve"

// Local controls the node that runs in the background of this host.
type Local struct {
	Home home.Dir
	// Exe is the binary that is started; if nil, the running one.
	Exe func() (string, error)
}

// Status describes the local node.
type Status struct {
	Configured bool
	// WebReady says that the node has a name and a login-protected web UI
	// ready to serve, allowing provider setup in a browser even before an LLM
	// model is configured.
	WebReady bool
	// WebPort is the HTTP port of the login-protected web UI when WebReady
	// holds; 0 otherwise.
	WebPort int
	Running bool
	ID      string
	Name    string
	Model   string
	// Provider is what the access the model is answered through is called:
	// the name the owner gave it, or what its service is commonly called,
	// like "iGate" or "localhost". An unconfigured node has none.
	Provider string
	// SessionAccess and SessionModel are the access and the model the agent
	// answers the sessions with, and ThreadAccess and ThreadModel those it
	// answers the thread with, if the owner chose others than their own;
	// "" otherwise.
	SessionAccess, SessionModel string
	ThreadAccess, ThreadModel   string
	// Debug says that the node is in debug mode, see home.Dir.Debug.
	Debug bool
	// Yolo says that the node is in yolo mode, see home.Dir.Yolo: its agent
	// runs a call that a rule of tools.ask would put to the owner without
	// asking.
	Yolo bool
	// Effort is how much the model thinks before it answers the owner, see
	// config.Config.Effort.
	Effort string
}

// Status reports how the node is configured and whether it is running.
func (l Local) Status() (Status, error) {
	cfg, err := l.Home.Config()
	if err != nil {
		return Status{}, err
	}
	s := Status{Configured: cfg.Complete(), WebReady: cfg.WebSetup(), ID: cfg.ID(), Name: cfg.Name, Model: cfg.Model, Debug: l.Home.Debug(), Yolo: l.Home.Yolo(), Effort: cfg.Effort}
	if s.WebReady {
		s.WebPort = cfg.Web.PortOr()
	}
	if access, err := l.Home.Credentials().Get(cfg.Access); err == nil {
		s.Provider = access.Label()
	}
	if access, model, own := cfg.SessionLLM(); own {
		s.SessionAccess, s.SessionModel = access, model
	}
	if access, model, own := cfg.ThreadLLM(); own {
		s.ThreadAccess, s.ThreadModel = access, model
	}
	if _, ok := l.Running(); ok {
		s.Running = true
	}
	return s, nil
}

// Running returns the process of the node if it is running.
func (l Local) Running() (daemon.Process, bool) { return l.Home.Service().Running() }

// Start runs the node in the background unless it is running already. A node
// that was not set up yet fails with config.ErrIncomplete.
func (l Local) Start() (daemon.Process, error) {
	if p, ok := l.Running(); ok {
		return p, nil
	}
	cfg, err := l.Home.Config()
	if err != nil {
		return daemon.Process{}, err
	}
	if !cfg.Servable() {
		return daemon.Process{}, config.ErrIncomplete
	}
	exe, err := l.Executable()
	if err != nil {
		return daemon.Process{}, err
	}
	return l.Home.Service().Start(exe, ServeCommand)
}

// Stop stops the node and reports whether it was running.
func (l Local) Stop() (bool, error) { return l.Home.Service().Stop() }

// osExecutable finds the running binary; tests replace it to get in the way.
var osExecutable = os.Executable

// Executable is the path of the running binary with symlinks resolved.
func Executable() (string, error) {
	exe, err := osExecutable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// Executable is the binary Start runs: Exe, or the running one.
func (l Local) Executable() (string, error) {
	if l.Exe != nil {
		return l.Exe()
	}
	return Executable()
}
