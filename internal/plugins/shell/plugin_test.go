package shell_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"ouroboros/internal/assistant"
	"ouroboros/internal/cli"
	"ouroboros/internal/cli/clitest"
	"ouroboros/internal/config"
	"ouroboros/internal/kernel"
	"ouroboros/plugin"
)

// call is the message that makes the fake LLM call a tool.
func call(tool string, args map[string]any) string {
	b, _ := json.Marshal(args)
	return "!" + tool + " " + string(b)
}

// The agent of the owner runs commands as the owner, in no sandbox.
func TestOwnerRunsCommands(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	s := clitest.Settings(t)
	if err := config.Save(s.Home, clitest.NodeConfig(s)); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(s.Home, "state")
	k := kernel.New()
	if err := k.Start(cli.Plugins(s, cli.Terminal{})...); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	a, ok := kernel.Service[*assistant.Assistant](k)
	if !ok {
		t.Fatal("no assistant service")
	}
	out, err := a.Ask(context.Background(), "chat", call("bash", map[string]any{"command": "pwd; echo x > " + state + "; cat " + state}), nil)
	if got := strings.TrimPrefix(out, "[gpt-4o] turns=3 last="); err != nil || got != "exit 0\n"+home+"\nx\n" {
		t.Errorf("bash: %q, %v", got, err)
	}
}

// The owner is shown which command the agent runs.
func TestToolView(t *testing.T) {
	s := clitest.Settings(t)
	var ctx *plugin.Context
	clitest.NewApp(t, s, "", plugin.New("viewer", func(c *plugin.Context, _ struct{}) error {
		ctx = c
		return nil
	}))
	if got := plugin.ToolLine(ctx, plugin.Step{Tool: "bash", Args: json.RawMessage(`{"command": "go test ./..."}`)}); got != "running go test ./..." {
		t.Errorf("tool line: %q", got)
	}
}
