package shell

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ouroboros/internal/sandbox"
)

// TestSandboxEnforcesGuardRules verifies that bash with sandbox="box" runs
// inside Guard.Box + sandbox.Command and enforces protected paths, node
// secrets, node home read-only, protectedBases, and allow/deny rules.
func TestSandboxEnforcesGuardRules(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skipf("sandbox unavailable on this host: %v", err)
	}
	w := newWorld(t)
	w.file("~/tmp/.keep", "")
	t.Setenv("TMPDIR", w.path("~/tmp"))
	w.file("~/base/README.md", "base-repo")
	w.file("~/work/ok.txt", "ok")
	w.file("~/work/secret.env", "TOP_SECRET=1")
	w.file("~/other/file.txt", "outside")
	w.guard.Workspace = w.path("~/work")
	w.guard.ProtectedBases = func() []string { return []string{w.path("~/base")} }

	ctx := context.Background()
	cfg := `{"sandbox":"box","allow":["~/work"],"deny":["~/work/secret.env"]}`

	// Protected path (~/.ssh/id_ed25519) cannot be read, modified, or deleted.
	got, err := w.bash(ctx, cfg, map[string]any{
		"command": "cat ~/.ssh/id_ed25519 2>&1; echo ---; (echo hack > ~/.ssh/id_ed25519) 2>&1; echo ---; rm ~/.ssh/id_ed25519 2>&1; true",
	})
	if err != nil {
		t.Fatalf("protected test failed to run: %v", err)
	}
	if strings.Contains(got, "the key") {
		t.Fatalf("sandbox leaked protected key: %q", got)
	}
	if w.content("~/.ssh/id_ed25519") != "the key" {
		t.Fatalf("protected key was modified: %q", w.content("~/.ssh/id_ed25519"))
	}

	// Node secret (~/.config/ouroboros/config.json) cannot be read and node home is read-only.
	got, err = w.bash(ctx, cfg, map[string]any{
		"command": "cat ~/.config/ouroboros/config.json 2>&1; echo ---; (echo hack > ~/.config/ouroboros/state) 2>&1; true",
	})
	if err != nil {
		t.Fatalf("secret test failed to run: %v", err)
	}
	if strings.Contains(got, "the secret") {
		t.Fatalf("sandbox leaked node secret: %q", got)
	}
	if w.content("~/.config/ouroboros/state") != "<none>" {
		t.Fatalf("node home was written inside sandbox: %q", w.content("~/.config/ouroboros/state"))
	}

	// Managed base repository checkout (protectedBases) is readable, not writable or deletable.
	got, err = w.bash(ctx, cfg, map[string]any{
		"command": "cat ~/base/README.md; echo; (echo x > ~/base/dirty) 2>&1; true",
	})
	if err != nil || !strings.Contains(got, "base-repo") {
		t.Fatalf("protected base read: %q, %v", got, err)
	}
	if w.content("~/base/dirty") != "<none>" {
		t.Fatalf("protected base was modified inside sandbox")
	}

	// Allow/deny: writing inside ~/work succeeds; writing outside ~/work fails;
	// denied file ~/work/secret.env is hidden and unwritable.
	got, err = w.bash(ctx, cfg, map[string]any{
		"command": `echo created > ~/work/new.txt; echo env=$OURO_SANDBOX; cat ~/work/secret.env 2>&1; (echo x > ~/other/nope.txt) 2>&1; true`,
	})
	if err != nil {
		t.Fatalf("allow/deny test failed to run: %v", err)
	}
	if !strings.Contains(got, "env=1") {
		t.Fatalf("expected OURO_SANDBOX=1 in sandboxed bash, got %q", got)
	}
	if strings.Contains(got, "TOP_SECRET") {
		t.Fatalf("sandbox leaked denied file: %q", got)
	}
	if w.content("~/work/new.txt") != "created\n" {
		t.Fatalf("expected write inside allow dir to succeed, got %q", w.content("~/work/new.txt"))
	}
	if w.content("~/other/nope.txt") != "<none>" {
		t.Fatalf("expected write outside allow dir to fail, got %q", w.content("~/other/nope.txt"))
	}

	// Network enabled mode runs cleanly too.
	got, err = w.bash(ctx, `{"sandbox":"box","network":true}`, map[string]any{"command": "echo net-ok"})
	if err != nil || got != "exit 0\nnet-ok\n" {
		t.Fatalf("sandbox with network: %q, %v", got, err)
	}
}

// TestSandboxFailClosed verifies that enabling sandbox="box" fails closed when
// the sandbox is unavailable, nested, in container mode, or Guard.Box fails,
// while sandbox="none" explicitly opts out.
func TestSandboxFailClosed(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()

	// Container mode cannot enforce Guard.Box restricted policies -> fail closed.
	t.Run("container mode fails closed", func(t *testing.T) {
		t.Setenv(sandbox.Env, string(sandbox.ModeContainer))
		_, err := w.bash(ctx, `{"sandbox":"box"}`, map[string]any{"command": "echo should-not-run"})
		if err == nil || !errors.Is(err, sandbox.ErrRestricted) || !strings.Contains(err.Error(), "fail-closed") {
			t.Fatalf("expected fail-closed ErrRestricted, got %v", err)
		}
		// Explicit opt-out ("none") still runs in container mode.
		got, err := w.bash(ctx, `{"sandbox":"none"}`, map[string]any{"command": "echo opt-out"})
		if err != nil || got != "exit 0\nopt-out\n" {
			t.Fatalf("sandbox none opt-out: %q, %v", got, err)
		}
	})

	// Nested sandbox (OURO_SANDBOX=1) fails closed.
	t.Run("nested fails closed", func(t *testing.T) {
		t.Setenv(sandbox.Env, "1")
		_, err := w.bash(ctx, `{"sandbox":"box"}`, map[string]any{"command": "echo nested"})
		if err == nil || !errors.Is(err, sandbox.ErrUnavailable) || !strings.Contains(err.Error(), "fail-closed") {
			t.Fatalf("expected fail-closed ErrUnavailable, got %v", err)
		}
	})

	// Guard.Box error after workDir succeeds fails closed before launching.
	t.Run("box policy error fails closed", func(t *testing.T) {
		calls := 0
		w.guard.Protected = func() ([]string, error) {
			calls++
			if calls == 1 {
				return nil, nil
			}
			return nil, errTest
		}
		t.Cleanup(func() { w.guard.Protected = func() ([]string, error) { return w.protected, nil } })
		_, err := w.bash(ctx, `{"sandbox":"box"}`, map[string]any{"command": "echo box-err"})
		if !errors.Is(err, errTest) {
			t.Fatalf("expected errTest from Guard.Box, got %v", err)
		}
	})
}

// TestSandboxDescriptionsAndService verifies transparent tool descriptions for
// both bash and service, as well as sandboxed service execution and fail-closed.
func TestSandboxDescriptionsAndService(t *testing.T) {
	w := newWorld(t)

	for _, tc := range []struct {
		cfg  string
		want string
	}{
		{`{}`, "in no sandbox"},
		{`{"sandbox":"none"}`, "in no sandbox"},
		{`{"sandbox":"box"}`, "in a sandbox (Guard.Box)"},
		{`{"sandbox":"box"}`, "outbound network access is disabled (loopback only)"},
		{`{"sandbox":"box","network":true}`, "outbound network access is enabled"},
	} {
		bashTool, err := Tool(w.guard).Configure(json.RawMessage(tc.cfg))
		if err != nil {
			t.Fatalf("bash Configure(%s): %v", tc.cfg, err)
		}
		if !strings.Contains(bashTool.Description, tc.want) {
			t.Errorf("bash(%s) description missing %q:\n%s", tc.cfg, tc.want, bashTool.Description)
		}
		sv := &supervisor{file: filepath.Join(t.TempDir(), "services.json"), logf: func(string, ...any) {}}
		svcTool, err := ServiceTool(sv, w.guard).Configure(json.RawMessage(tc.cfg))
		if err != nil {
			t.Fatalf("service Configure(%s): %v", tc.cfg, err)
		}
		if !strings.Contains(svcTool.Description, tc.want) {
			t.Errorf("service(%s) description missing %q:\n%s", tc.cfg, tc.want, svcTool.Description)
		}
	}

	// Service with sandbox="box" fails closed in container mode.
	t.Setenv(sandbox.Env, string(sandbox.ModeContainer))
	sv := &supervisor{file: filepath.Join(t.TempDir(), "services.json"), logf: func(string, ...any) {}}
	svcTool, err := ServiceTool(sv, w.guard).Configure(json.RawMessage(`{"sandbox":"box"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcTool.Run(context.Background(), json.RawMessage(`{"action":"start","name":"s","command":"sleep 1"}`)); err == nil || !errors.Is(err, sandbox.ErrRestricted) {
		t.Fatalf("service sandbox fail-closed: %v", err)
	}
	// Invalid service settings are rejected.
	if _, err := ServiceTool(sv, w.guard).Configure(json.RawMessage(`{"sandbox":"bad"}`)); err == nil {
		t.Fatal("expected invalid service sandbox setting to fail")
	}
	_ = os.DevNull
}
