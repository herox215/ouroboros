package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
)

// Mode says how commands are isolated when Command runs them.
type Mode string

const (
	// ModeHost uses the operating system's sandbox: bubblewrap with seccomp on
	// Linux, sandbox-exec on macOS.
	ModeHost Mode = "host"
	// ModeContainer declares that an enclosing container already isolates this
	// process from the host. Only unrestricted policies (full filesystem write
	// access, network allowed, no hidden or read-only overrides) run directly;
	// restricted or peer policies fail closed.
	ModeContainer Mode = "container"
	// nestedValue is assigned to Env inside a child command spawned by Command
	// so that sandboxes never nest.
	nestedValue = "1"
)

// ErrRestricted means a restricted sandbox policy was requested in container
// mode, where no in-container namespace or seccomp sandbox is active to hide
// node secrets or block network access.
var ErrRestricted = errors.New("container sandbox mode cannot enforce restricted filesystem or network policies")

var configuredMode atomic.Value // holds Mode

// Configure sets the fallback sandbox mode from node configuration ("" or
// "host" for ModeHost, "container" for ModeContainer). An explicit
// OURO_SANDBOX environment variable still takes precedence.
func Configure(mode string) (Mode, error) {
	parsed, err := parseMode(mode)
	if err != nil {
		return "", err
	}
	configuredMode.Store(parsed)
	return ResolveMode(mode)
}

// ResolveMode returns the effective sandbox Mode, giving precedence to the
// OURO_SANDBOX environment variable over configMode.
func ResolveMode(configMode string) (Mode, error) {
	if raw := strings.TrimSpace(os.Getenv(Env)); raw != "" && raw != nestedValue {
		return parseMode(raw)
	}
	if strings.TrimSpace(configMode) != "" {
		return parseMode(configMode)
	}
	if stored, ok := configuredMode.Load().(Mode); ok && stored != "" {
		return stored, nil
	}
	return ModeHost, nil
}

func parseMode(raw string) (Mode, error) {
	switch m := Mode(strings.TrimSpace(raw)); m {
	case "", ModeHost:
		return ModeHost, nil
	case ModeContainer:
		return ModeContainer, nil
	default:
		return "", fmt.Errorf("%w: invalid %s=%q (expected %q or %q)", ErrUnavailable, Env, raw, ModeHost, ModeContainer)
	}
}

// Unrestricted reports whether p asks for no per-command restrictions beyond an
// enclosing container: full root write access, network access enabled, and no
// hidden or read-only paths.
func (p Policy) Unrestricted() bool {
	return p.Network && len(p.Hidden) == 0 && len(p.ReadOnly) == 0 && slices.Equal(p.Writable, []string{"/"})
}

func containerCommand(ctx context.Context, p Policy, path string, args []string) (*exec.Cmd, error) {
	if !p.Unrestricted() {
		return nil, fmt.Errorf("%w: %w (use %s=%s with bubblewrap enabled for restricted or peer policies)",
			ErrUnavailable, ErrRestricted, Env, ModeHost)
	}
	return exec.CommandContext(ctx, path, args...), nil
}
