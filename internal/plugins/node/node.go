// Package node is the plugin with the commands that start, stop and run the
// local node, and the setup dialog that configures it.
package node

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"

	"ouroboros/internal/board"
	"ouroboros/internal/home"
	"ouroboros/internal/node"
	"ouroboros/internal/plugins/base"
	"ouroboros/internal/session"
	"ouroboros/plugin"
)

// Options are how the node runs.
type Options struct {
	Log    io.Writer // of the node that runs in the foreground
	OnStop func()    // called when the node in the foreground stops; may be nil
	// Profile is handed the Profile of the node in dir once the plugin is
	// started, for the frame of ouro to run the profiles of a node in one
	// process; may be nil.
	Profile func(*Profile)
}

// needs are the services the plugin uses.
type needs struct {
	Console  *plugin.Console
	Sessions *session.Service
}

// Plugin contributes the commands that start, stop and run the node in dir.
// On its local Unix socket it serves the sessions of the owner and board APIs.
func Plugin(dir home.Dir, o Options) plugin.Plugin {
	return plugin.New("node", func(ctx *plugin.Context, n needs) error {
		c := &nodeCommands{
			term:     n.Console,
			sessions: n.Sessions,
			local:    node.Local{Home: dir},
			serving:  []func() []plugin.Serving{func() []plugin.Serving { return plugin.All[plugin.Serving](ctx) }},
			wizard:   &wizard{term: n.Console, home: dir, providers: func() []plugin.Provider { return plugin.All[plugin.Provider](ctx) }},
			server: node.Server{
				Home: dir, Log: dir.LogTo(o.Log),
				Local: localMux(session.Handler(n.Sessions), func() *board.Service {
					if all := plugin.All[*board.Service](ctx); len(all) > 0 {
						return all[0]
					}
					return nil
				}),
				OnStop: func() {
					// The answers on their way are stopped with the node,
					// and the log says what they waited for.
					n.Sessions.Close()
					// Then what the plugins keep running, such as services:
					// nothing of the node outlives it.
					for _, s := range plugin.All[plugin.Serving](ctx) {
						if s.Stop != nil {
							s.Stop()
						}
					}
					if o.OnStop != nil {
						o.OnStop()
					}
				},
			},
		}
		plugin.Add(ctx, plugin.Command{Name: "start", Args: "[--setup]", Help: "start the node (asks for the LLM access + model on first run)", Run: c.start})
		plugin.Add(ctx, plugin.Command{Name: "stop", Help: "stop the node", Run: c.stop})
		plugin.Add(ctx, plugin.Command{Name: "status", Args: "[--check]", Help: "show the local node (--check exits 1 unless running and reachable)", Run: c.status})
		plugin.Add(ctx, plugin.Command{Name: node.ServeCommand, Help: "run the node in the foreground", Run: c.serve})
		plugin.Add(ctx, plugin.Command{Name: "profile", Args: "[add NAME | rename PROFILE NAME]",
			Help: "list the profiles of the node, add one or rename one; ouro --profile PROFILE COMMAND runs a command for one", Run: c.profile})
		if o.Profile != nil {
			o.Profile(&Profile{commands: c})
		}
		return nil
	})
}

// localMux routes /boards and /accounts requests on ouro.sock to the profile's
// board.Service when the board plugin is active, and all other requests to the
// session handler.
func localMux(sessions http.Handler, boardSvc func() *board.Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isBoardRoute(r.URL.Path) {
			if svc := boardSvc(); svc != nil {
				svc.Handler().ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}
		sessions.ServeHTTP(w, r)
	})
}

func isBoardRoute(path string) bool {
	return path == "/boards" || strings.HasPrefix(path, "/boards/") ||
		path == "/accounts" || strings.HasPrefix(path, "/accounts/")
}

type nodeCommands struct {
	term     *plugin.Console
	sessions *session.Service
	local    node.Local
	wizard   *wizard
	server   node.Server
	// joined are the sessions of the profiles the node runs, sessions
	// among them; nil for a node of one profile.
	joined []*session.Service
	// serving are what the plugins of the profiles the node runs do as it
	// serves, see plugin.Serving: this profile's first.
	serving []func() []plugin.Serving
}

func (c *nodeCommands) start(ctx context.Context, args []string) error {
	setup := false
	for _, arg := range args {
		if arg != "--setup" {
			return fmt.Errorf("unknown flag %q", arg)
		}
		setup = true
	}
	if p, ok := c.local.Running(); ok {
		// A node a front end started stops with it, unless the owner
		// wants it to run. A node of an older build knows no keeping, and
		// runs as it did.
		session.NewClient(c.local.Home).Keep(ctx)
		fmt.Fprintf(c.term.Out, "● already running (pid %d)\n", p.PID)
		return nil
	}
	cfg, err := c.local.Home.Config()
	if err != nil {
		return err
	}
	if setup || !cfg.Servable() {
		if cfg, err = c.wizard.run(ctx, cfg); err != nil {
			return err
		}
	}
	id, err := c.local.Home.ID()
	if err != nil {
		return err
	}
	if _, err := c.local.Start(); err != nil {
		return err
	}
	fmt.Fprintf(c.term.Out, "● ouroboros %s (%s) online → %s\n", id, cfg.Name, cmp.Or(cfg.Model, "(setup)"))
	return nil
}

func (c *nodeCommands) stop(context.Context, []string) error {
	stopped, err := c.local.Stop()
	if err != nil {
		return err
	}
	if stopped {
		fmt.Fprintln(c.term.Out, "○ stopped")
	} else {
		fmt.Fprintln(c.term.Out, "○ not running")
	}
	return nil
}

// serve runs the node in the foreground until ctx is done or a signal arrives.
func (c *nodeCommands) serve(ctx context.Context, _ []string) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, end := context.WithCancel(ctx)
	defer end()
	c.sessions.Attach(end)
	profiles := c.joined
	if profiles == nil {
		profiles = []*session.Service{c.sessions}
	}
	// What the plugins of a node that ended without stopping left is
	// cleaned up before anything goes on.
	for _, all := range c.serving {
		for _, s := range all() {
			if s.Start != nil {
				s.Start()
			}
		}
	}
	for _, s := range profiles {
		s.GoOn()
	}
	server := c.server
	// What serve started stops with the node, also with one that did not
	// start: the node stops each profile as it stops, and serve stops those
	// it did not, each once.
	stops := []func(){sync.OnceFunc(server.OnStop)}
	server.OnStop = stops[0]
	server.Profiles = slices.Clone(server.Profiles)
	for i, p := range server.Profiles {
		stops = append(stops, sync.OnceFunc(p.OnStop))
		server.Profiles[i].OnStop = stops[i+1]
	}
	err := server.Run(ctx)
	for _, stop := range stops {
		stop()
	}
	return base.WithHint(err)
}

// Profile is the part of the plugin that runs one profile of a node: what
// serve runs for it. The frame of ouro joins the others to the first, see
// Join; no plugin gets it.
type Profile struct {
	commands *nodeCommands
	joined   []*session.Service // the sessions of p and of those it joined
}

// Join lets the node of p run the profile other in its process, with the
// agent, the sessions and the plugins other was started with: on its socket,
// and stopping and starting anew with it. It is to be called before the node
// runs.
func (p *Profile) Join(other *Profile) {
	p.commands.server.Profiles = append(p.commands.server.Profiles, other.commands.server)
	if p.joined == nil {
		p.joined = []*session.Service{p.commands.sessions}
	}
	p.joined = append(p.joined, other.commands.sessions)
	p.commands.joined = p.joined
	p.commands.serving = append(p.commands.serving, other.commands.serving...)
	session.Share(p.joined...)
}
