package cli_test

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ouroboros/internal/cli"
	"ouroboros/internal/config"
	"ouroboros/internal/home"
)

func TestNewBootstrapsFromEnvAndFailsClosed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	workspaces := filepath.Join(t.TempDir(), "workspaces")
	t.Setenv(home.WorkspacesEnv, workspaces)
	t.Setenv(home.WebEnabledEnv, "true")
	t.Setenv(home.WebUserEnv, "admin")
	t.Setenv(home.WebPasswordEnv, "")

	term := cli.Terminal{In: strings.NewReader(""), Out: io.Discard}
	if _, err := cli.New(cli.Settings{Home: dir}, term); err == nil || !strings.Contains(err.Error(), "requires a password") {
		t.Fatalf("missing password should fail closed: %v", err)
	}

	t.Setenv(home.NameEnv, "docker-node")
	t.Setenv(home.WebPasswordEnv, "strong-password")
	if _, err := cli.New(cli.Settings{Home: dir}, term); err != nil {
		t.Fatalf("cli.New with valid bootstrap env: %v", err)
	}
	cfg, err := home.Dir(dir).Config()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.WebSetup() || !slices.Equal(cfg.PluginsOff(), config.HeadlessPluginsOff()) {
		t.Fatalf("bootstrapped config = %+v", cfg)
	}
	ws, err := home.Dir(dir).Workspace()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ws); err != nil {
		t.Fatalf("workspace %s was not created by cli.New: %v", ws, err)
	}
}
