package config

import "fmt"

// Sandbox modes of a node: host uses the platform sandbox (bubblewrap on
// Linux, sandbox-exec on macOS), and container relies on an enclosing
// container for outer host isolation while refusing restricted or networkless
// policies that the container alone cannot enforce.
const (
	SandboxHost      = "host"
	SandboxContainer = "container"
)

// HeadlessPluginsOff returns the plugins disabled by default when a headless
// container node is bootstrapped for the first time: desktop integration,
// screen control, self-update and the local desktop browser. The web UI
// (plugin "gui"), task board, scheduler, memory and MCP stay active.
func HeadlessPluginsOff() []string {
	return []string{"browser", "computer", "desktop", "update"}
}

// WebSetup reports whether the node is ready to serve its login-protected web
// UI so that the owner can configure LLM providers in the browser, even though
// no default LLM access and model have been chosen yet.
func (c Config) WebSetup() bool {
	return !c.Complete() && c.Name != "" && c.Web.Ready()
}

// Servable reports whether "ouro serve" may start with this configuration:
// either a full LLM configuration is present, or WebSetup holds.
func (c Config) Servable() bool {
	return c.Complete() || c.WebSetup()
}

// ValidSandbox reports whether mode is a known sandbox setting. An empty
// string stands for SandboxHost.
func ValidSandbox(mode string) error {
	if mode != "" && mode != SandboxHost && mode != SandboxContainer {
		return fmt.Errorf("sandbox is %q or %q, not %q", SandboxHost, SandboxContainer, mode)
	}
	return nil
}
