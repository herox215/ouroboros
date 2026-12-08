package example_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"ouroboros/internal/cli"
	"ouroboros/internal/cli/clitest"
	"ouroboros/plugin"
	"ouroboros/plugin/example"
)

// contributions is ouro for the node of s with the example plugin, as the
// context to read what it contributed.
func contributions(t *testing.T, s cli.Settings) *plugin.Context {
	t.Helper()
	var ctx *plugin.Context
	clitest.NewApp(t, s, "", example.Plugin(), plugin.New("reader", func(c *plugin.Context, _ struct{}) error {
		ctx = c
		return nil
	}))
	return ctx
}

// The command greets by name and validates its arguments.
func TestGreetCommand(t *testing.T) {
	alpha := clitest.Settings(t)
	greet := func(args ...string) (string, error) {
		t.Helper()
		app, out := clitest.NewApp(t, alpha, "", example.Plugin())
		err := app.Run(context.Background(), append([]string{"greet"}, args...))
		return out.String(), err
	}
	if out, err := greet("Ada"); err != nil || out != "hello Ada\n" {
		t.Fatalf("got %q, %v", out, err)
	}
	if _, err := greet(); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("without arguments: %v", err)
	}
}

// The agent greets by name with the tool of the plugin, its owner is shown
// whom it greets, and the TUI screen shows and clears recorded greetings.
func TestAgentToolAndScreen(t *testing.T) {
	alpha := clitest.Settings(t)
	ctx := contributions(t, alpha)

	tools := plugin.All[plugin.Tool](ctx)
	at := slices.IndexFunc(tools, func(tool plugin.Tool) bool { return tool.Name == example.Tool })
	if at < 0 {
		t.Fatalf("tools %+v", tools)
	}
	screens := slices.DeleteFunc(plugin.All[plugin.Screen](ctx), func(s plugin.Screen) bool { return s.Command != "greetings" })
	if len(screens) != 1 || screens[0].Command != "greetings" || screens[0].Title != "Greetings" || len(screens[0].Actions) != 1 {
		t.Fatalf("screens %+v", screens)
	}
	screen, clear := screens[0].Body, screens[0].Actions[0].Run

	if got, err := screen(context.Background()); err != nil || got != "No greetings yet." {
		t.Fatalf("initial screen: %q, %v", got, err)
	}

	call := json.RawMessage(`{"name":"Ada"}`)
	if got, err := tools[at].Run(context.Background(), call); err != nil || got != "hello Ada" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := tools[at].Run(context.Background(), json.RawMessage(`{"name":"  "}`)); err == nil {
		t.Fatal("empty name should fail")
	}

	for args, want := range map[string]string{string(call): "greeting Ada", `{}`: "", `"Ada"`: ""} {
		if got := plugin.ToolLine(ctx, plugin.Step{Tool: example.Tool, Args: json.RawMessage(args)}); got != want {
			t.Errorf("shown of %s: %q, want %q", args, got, want)
		}
	}

	if got, err := screen(context.Background()); err != nil || got != "hello Ada" {
		t.Fatalf("screen after greet: %q, %v", got, err)
	}
	if got, err := clear(context.Background()); err != nil || got != "cleared 1 greetings" {
		t.Fatalf("clear: %q, %v", got, err)
	}
	if got, err := screen(context.Background()); err != nil || got != "No greetings yet." {
		t.Fatalf("screen after clear: %q, %v", got, err)
	}
}

// The plugin needs the console: without the plugin that provides it ouro does
// not start.
func TestNeedsTheConsole(t *testing.T) {
	if _, err := cli.NewWith(example.Plugin()); err == nil || !strings.Contains(err.Error(), "plugin example needs *plugin.Console") {
		t.Fatalf("got %v", err)
	}
}
