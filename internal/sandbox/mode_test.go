package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestContainerSandboxMode(t *testing.T) {
	t.Cleanup(func() {
		configuredMode.Store(ModeHost)
	})

	// Without an environment override or a stored mode, ResolveMode falls back
	// to ModeHost.
	t.Setenv(Env, "")
	configuredMode = atomic.Value{}
	if got, err := ResolveMode(""); err != nil || got != ModeHost {
		t.Fatalf("unconfigured mode = %q, %v", got, err)
	}

	// Invalid modes in Configure or OURO_SANDBOX fail closed (no silent fallback).
	if _, err := Configure("bogus"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Configure(bogus) = %v", err)
	}
	if _, err := Configure(string(ModeContainer)); err != nil {
		t.Fatalf("Configure(container) = %v", err)
	}
	if got, err := ResolveMode(""); err != nil || got != ModeContainer {
		t.Fatalf("stored mode = %q, %v", got, err)
	}
	if got, err := ResolveMode("host"); err != nil || got != ModeHost {
		t.Fatalf("explicit config mode = %q, %v", got, err)
	}
	if _, err := Configure(""); err != nil {
		t.Fatalf("Configure(\"\") = %v", err)
	}
	if got, err := ResolveMode(""); err != nil || got != ModeHost {
		t.Fatalf("default mode = %q, %v", got, err)
	}

	t.Setenv(Env, "invalid")
	if err := Available(); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "invalid OURO_SANDBOX") {
		t.Fatalf("Available with invalid env = %v", err)
	}
	if _, err := Command(context.Background(), Policy{Writable: []string{"/"}, Network: true}, "true"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Command with invalid env = %v", err)
	}

	// Container mode is not nested, reports Available() == nil, runs unrestricted
	// commands, and marks children as nested (OURO_SANDBOX=1).
	t.Setenv(Env, string(ModeContainer))
	if Nested() {
		t.Fatal("OURO_SANDBOX=container must not report Nested()")
	}
	if err := Available(); err != nil {
		t.Fatalf("Available in container mode = %v", err)
	}

	unrestricted := Policy{Writable: []string{"/"}, Network: true}
	if !unrestricted.Unrestricted() {
		t.Fatal("expected policy to be unrestricted")
	}
	cmd, err := Command(context.Background(), unrestricted, "sh", "-c", `printf "%s" "$OURO_SANDBOX"`)
	if err != nil {
		t.Fatalf("unrestricted container command: %v", err)
	}
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "1" {
		t.Fatalf("container command output = %q, %v", out, err)
	}

	// Every restricted or peer policy fails closed in container mode.
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	_ = os.WriteFile(secret, []byte("s"), 0o600)
	for _, restricted := range []Policy{
		{}, // peer with no allow list and no network
		{Writable: []string{"/"}, Network: false},
		{Writable: []string{dir}, Network: true},
		{Writable: []string{"/"}, ReadOnly: []string{dir}, Network: true},
		{Writable: []string{"/"}, Hidden: []string{secret}, Network: true},
	} {
		if restricted.Unrestricted() {
			t.Fatalf("policy %+v reported as unrestricted", restricted)
		}
		_, err := Command(context.Background(), restricted, "true")
		if !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrRestricted) {
			t.Fatalf("restricted policy %+v in container mode = %v", restricted, err)
		}
	}
}
