package browser_test

import (
	"context"
	"strings"
	"testing"

	"ouroboros/internal/assistant"
	"ouroboros/internal/cli"
	"ouroboros/internal/cli/clitest"
	"ouroboros/internal/config"
	"ouroboros/internal/kernel"
)

func TestMain(m *testing.M) { clitest.Main(m) }

// The agent of the owner has the tool browser.
func TestOwnerHasTheBrowser(t *testing.T) {
	s := clitest.Settings(t)
	if err := config.Save(s.Home, clitest.NodeConfig(s)); err != nil {
		t.Fatal(err)
	}
	k := kernel.New()
	if err := k.Start(cli.Plugins(s, cli.Terminal{})...); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	a, ok := kernel.Service[*assistant.Assistant](k)
	if !ok {
		t.Fatal("no assistant service")
	}
	out, err := a.Ask(context.Background(), "chat", `!browser {"action": "close"}`, nil)
	if err != nil || !strings.Contains(out, "there is no tab to close") {
		t.Fatalf("browser: %q, %v", out, err)
	}
}
