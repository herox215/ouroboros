// Package example is a complete plugin, to copy for a new one: it adds a
// command, a tool for the agent with a live status view, and a screen in the
// terminal UI.
//
// Like every plugin it imports ouroboros/plugin and nothing else of ouro. It
// is not part of the standard ouro: to try it, add example.Plugin() to the
// list in internal/cli (Plugins).
package example

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"ouroboros/plugin"
)

// Tool is the tool with which the agent greets someone.
const Tool = "greet"

// toolArgs are the arguments of Tool; the JSON names are those of its params.
type toolArgs struct {
	Name string `json:"name"`
}

// needs are the services the plugin uses: ouro starts it after the plugins
// that provide them.
type needs struct {
	Console *plugin.Console
}

// Plugin adds the command "ouro greet", the tool "greet" and the screen
// "Greetings" of the terminal UI.
func Plugin() plugin.Plugin {
	return plugin.New("example", func(ctx *plugin.Context, n needs) error {
		g := &greeter{}
		plugin.Add(ctx, plugin.Command{Name: "greet", Args: "NAME", Help: "greet NAME", Run: func(_ context.Context, args []string) error {
			if len(args) != 1 {
				return errors.New("usage: ouro greet NAME")
			}
			fmt.Fprintln(n.Console.Out, g.greet(args[0]))
			return nil
		}})

		// For the agents: the tool, and what the owner is shown while the
		// agent waits for its result.
		plugin.Add(ctx, plugin.NewTool(Tool, "Greet someone by name and return the greeting.",
			[]plugin.Param{{Name: "name", Description: "who to greet"}},
			func(_ context.Context, args toolArgs) (string, error) {
				if strings.TrimSpace(args.Name) == "" {
					return "", errors.New(`needs "name"`)
				}
				return g.greet(args.Name), nil
			}))
		plugin.Add(ctx, plugin.ToolView{Tool: Tool, Show: func(args json.RawMessage) string {
			var call toolArgs
			if json.Unmarshal(args, &call) != nil || call.Name == "" {
				return ""
			}
			return "greeting " + call.Name
		}})

		// For the terminal UI: /greetings opens the screen, on which an action
		// clears the recorded greetings.
		plugin.Add(ctx, plugin.Screen{Command: "greetings", Title: "Greetings", Body: g.screen,
			Actions: []plugin.Action{{Name: "clear", Run: g.clear}}})
		return nil
	})
}

// greeter keeps the greetings it produced for the screen.
type greeter struct {
	mu      sync.Mutex
	history []string
}

func (g *greeter) greet(name string) string {
	reply := fmt.Sprintf("hello %s", name)
	g.mu.Lock()
	g.history = append(g.history, reply)
	g.mu.Unlock()
	return reply
}

func (g *greeter) screen(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.history) == 0 {
		return "No greetings yet.", nil
	}
	return strings.Join(g.history, "\n"), nil
}

func (g *greeter) clear(context.Context) (string, error) {
	g.mu.Lock()
	n := len(g.history)
	g.history = nil
	g.mu.Unlock()
	return fmt.Sprintf("cleared %d greetings", n), nil
}
