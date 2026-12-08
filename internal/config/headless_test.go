package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHeadlessAndSandboxConfig(t *testing.T) {
	if got := HeadlessPluginsOff(); !slices.Equal(got, []string{"browser", "computer", "desktop", "update"}) {
		t.Fatalf("HeadlessPluginsOff = %v", got)
	}
	var empty Config
	if empty.WebSetup() || empty.Servable() {
		t.Fatalf("empty config should not be servable: %+v", empty)
	}
	webOnly := Config{
		Name: "delphi",
		Web:  Web{Enabled: true, User: "admin", Password: "argon2id$v=19$m=65536,t=3,p=2$c2FsdHNhbHRzYWx0$a2V5a2V5a2V5"},
	}
	if !webOnly.WebSetup() || !webOnly.Servable() || webOnly.Complete() {
		t.Fatalf("web setup config: WebSetup=%v Servable=%v Complete=%v", webOnly.WebSetup(), webOnly.Servable(), webOnly.Complete())
	}
	complete := webOnly
	complete.Access, complete.Model = "acc1", "gpt-5"
	if complete.WebSetup() || !complete.Servable() || !complete.Complete() {
		t.Fatalf("complete config: WebSetup=%v Servable=%v Complete=%v", complete.WebSetup(), complete.Servable(), complete.Complete())
	}

	for _, okMode := range []string{"", SandboxHost, SandboxContainer} {
		if err := ValidSandbox(okMode); err != nil {
			t.Fatalf("ValidSandbox(%q): %v", okMode, err)
		}
	}
	if err := ValidSandbox("none"); err == nil || !strings.Contains(err.Error(), "sandbox is") {
		t.Fatalf("ValidSandbox(none) = %v", err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"sandbox":"none"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "sandbox is") {
		t.Fatalf("Load invalid sandbox = %v", err)
	}
}
