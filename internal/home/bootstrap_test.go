package home

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ouroboros/internal/config"
	"ouroboros/internal/web"
)

func TestBootstrapInactive(t *testing.T) {
	dir := Dir(filepath.Join(t.TempDir(), "fresh"))
	changed, err := dir.Bootstrap(BootstrapOptions{OpenAIBaseURL: "http://localhost:4000/v1", OpenAIAPIKey: "sk-1"})
	if err != nil || changed {
		t.Fatalf("inactive bootstrap = %v, %v", changed, err)
	}
	if _, err := os.Stat(string(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inactive bootstrap touched %s: %v", dir, err)
	}
}

func TestBootstrapFromEnvAndRestartPersistence(t *testing.T) {
	dir := Dir(filepath.Join(t.TempDir(), "data"))
	workspaces := filepath.Join(t.TempDir(), "workspaces")
	t.Setenv(WorkspacesEnv, workspaces)
	t.Setenv(NameEnv, "delphi-ouro")
	t.Setenv(WebEnabledEnv, "true")
	t.Setenv(WebPortEnv, "41345")
	t.Setenv(WebUserEnv, "lucas")
	t.Setenv(WebPasswordEnv, "super-secret-pass")
	t.Setenv(WebPasswordHashEnv, "")
	t.Setenv(WebPasswordFileEnv, "")
	t.Setenv(ModelEnv, "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")

	changed, err := dir.BootstrapFromEnv()
	if err != nil || !changed {
		t.Fatalf("first bootstrap = %v, %v", changed, err)
	}
	raw, err := os.ReadFile(filepath.Join(string(dir), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "super-secret-pass") {
		t.Fatalf("plaintext password written to config.json:\n%s", raw)
	}
	cfg, err := dir.Config()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.WebSetup() || !cfg.Servable() || cfg.Name != "delphi-ouro" || cfg.Web.Port != 41345 || cfg.Web.User != "lucas" {
		t.Fatalf("bootstrapped config: %+v", cfg)
	}
	if !web.Verify(cfg.Web.Password, "super-secret-pass") {
		t.Fatalf("stored hash does not verify: %q", cfg.Web.Password)
	}
	if !slices.Equal(cfg.PluginsOff(), config.HeadlessPluginsOff()) || cfg.PrivateKey == "" || cfg.Tools == nil {
		t.Fatalf("defaults missing: plugins=%v key=%q tools=%+v", cfg.PluginsOff(), cfg.PrivateKey, cfg.Tools)
	}
	ws, err := dir.Workspace()
	if err != nil || filepath.Dir(ws) != workspaces {
		t.Fatalf("workspace = %q, %v (want parent %q)", ws, err, workspaces)
	}

	// Restart without OURO_WEB_PASSWORD preserves the stored Argon2id hash and config.
	savedHash := cfg.Web.Password
	t.Setenv(WebPasswordEnv, "")
	t.Setenv(NameEnv, "ignored-on-restart")
	changed, err = dir.BootstrapFromEnv()
	if err != nil || changed {
		t.Fatalf("restart bootstrap = %v, %v", changed, err)
	}
	after, err := dir.Config()
	if err != nil || after.Web.Password != savedHash || after.Name != "delphi-ouro" {
		t.Fatalf("after restart: %+v, %v", after, err)
	}
}

func TestBootstrapPasswordFileAndHashAndHostnameFallback(t *testing.T) {
	secretFile := filepath.Join(t.TempDir(), "web_password")
	if err := os.WriteFile(secretFile, []byte("docker-secret-pw\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir1 := Dir(filepath.Join(t.TempDir(), "from-file"))
	changed, err := dir1.Bootstrap(BootstrapOptions{
		WebEnabled:      "true",
		WebUser:         "admin",
		WebPasswordFile: secretFile,
		Hostname:        func() (string, error) { return "container-host", nil },
	})
	if err != nil || !changed {
		t.Fatalf("from file = %v, %v", changed, err)
	}
	cfg1, _ := dir1.Config()
	if cfg1.Name != "container-host" || cfg1.Web.Port != config.DefaultWebPort || !web.Verify(cfg1.Web.Password, "docker-secret-pw") {
		t.Fatalf("cfg1 = %+v", cfg1)
	}

	precomputed, err := web.Hash("another-strong-pw")
	if err != nil {
		t.Fatal(err)
	}
	dir2 := Dir(filepath.Join(t.TempDir(), "from-hash"))
	changed, err = dir2.Bootstrap(BootstrapOptions{
		WebEnabled:      "true",
		WebUser:         "admin",
		WebPasswordHash: precomputed,
		Hostname:        func() (string, error) { return "", errors.New("no hostname") },
	})
	if err != nil || !changed {
		t.Fatalf("from hash = %v, %v", changed, err)
	}
	cfg2, _ := dir2.Config()
	if cfg2.Name != "ouroboros" || cfg2.Web.Password != precomputed {
		t.Fatalf("cfg2 = %+v", cfg2)
	}
}

func TestBootstrapPartialConfigAndInitialLLM(t *testing.T) {
	dir := Dir(filepath.Join(t.TempDir(), "partial"))
	// Pre-existing incomplete config with custom Name, Plugins, Tools, PrivateKey and Port.
	hash, _ := web.Hash("already-hashed")
	initial := config.Config{
		Name:    "kept-name",
		Plugins: &config.Plugins{Off: []string{"desktop"}},
		Tools:   config.DefaultTools(),
		Web:     config.Web{Port: 42000, User: "kept-user", Password: hash},
	}
	if err := config.Save(string(dir), initial); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Identity(); err != nil {
		t.Fatal(err)
	}
	// Step 1: seed initial OpenAI & DeepSeek credentials without enabling web or picking a model yet.
	changed, err := dir.Bootstrap(BootstrapOptions{
		Name:           "other",
		OpenAIBaseURL:  "http://delphi:4000/v1/",
		OpenAIAPIKey:   "sk-litellm",
		DeepSeekAPIKey: "sk-deepseek",
	})
	if err != nil || !changed {
		t.Fatalf("seed accesses = %v, %v", changed, err)
	}
	list, err := dir.Credentials().List()
	if err != nil || len(list) != 2 {
		t.Fatalf("seeded credentials = %+v, %v", list, err)
	}

	// Step 2: run again with OURO_MODEL and OURO_WEB_ENABLED=true; reuses existing credentials without duplicating.
	changed, err = dir.Bootstrap(BootstrapOptions{
		Model:          "deepseek-v4-pro",
		WebEnabled:     "true",
		WebPort:        "43000",
		OpenAIBaseURL:  "http://delphi:4000/v1/",
		OpenAIAPIKey:   "sk-litellm",
		DeepSeekAPIKey: "sk-deepseek",
	})
	if err != nil || !changed {
		t.Fatalf("complete partial = %v, %v", changed, err)
	}
	list2, _ := dir.Credentials().List()
	if len(list2) != 2 {
		t.Fatalf("credentials duplicated: %+v", list2)
	}
	cfg, _ := dir.Config()
	if !cfg.Complete() || cfg.Name != "kept-name" || cfg.Access != list[0].ID || cfg.Model != "deepseek-v4-pro" ||
		cfg.Web.Port != 42000 || cfg.Web.User != "kept-user" || cfg.Web.Password != hash ||
		!slices.Equal(cfg.PluginsOff(), []string{"desktop"}) {
		t.Fatalf("completed config = %+v", cfg)
	}

	// DeepSeek alone becomes the first access when OpenAI vars are unset; an
	// already-assigned Access in a partial config is left untouched.
	dsDir := Dir(filepath.Join(t.TempDir(), "deepseek-only"))
	if _, err := dsDir.Bootstrap(BootstrapOptions{Name: "ds", Model: "deepseek-chat", DeepSeekAPIKey: "sk-ds"}); err != nil {
		t.Fatalf("deepseek-only: %v", err)
	}
	if dsCfg, _ := dsDir.Config(); !dsCfg.Complete() || dsCfg.Model != "deepseek-chat" {
		t.Fatalf("dsCfg = %+v", dsCfg)
	}

	presetAccess := Dir(filepath.Join(t.TempDir(), "preset-access"))
	if err := config.Save(string(presetAccess), config.Config{Access: "acc-existing"}); err != nil {
		t.Fatal(err)
	}
	if _, err := presetAccess.Bootstrap(BootstrapOptions{Name: "preset"}); err != nil {
		t.Fatalf("preset access: %v", err)
	}
}

func TestBootstrapErrors(t *testing.T) {
	goodHash, _ := web.Hash("valid-password")
	shortFile := filepath.Join(t.TempDir(), "short")
	_ = os.WriteFile(shortFile, []byte("short\n"), 0o600)

	cases := []struct {
		name string
		opts BootstrapOptions
		want string
	}{
		{"invalid name", BootstrapOptions{Name: "bad\tname"}, NameEnv},
		{"invalid web enabled", BootstrapOptions{WebEnabled: "maybe"}, WebEnabledEnv},
		{"non-numeric web port", BootstrapOptions{WebPort: "abc"}, WebPortEnv},
		{"low web port", BootstrapOptions{WebPort: "80"}, WebPortEnv},
		{"invalid web user", BootstrapOptions{WebUser: "bad\x00user"}, WebUserEnv},
		{"multiple password sources", BootstrapOptions{WebUser: "admin", WebPassword: "password123", WebPasswordHash: goodHash}, "only one of"},
		{"invalid password hash", BootstrapOptions{WebUser: "admin", WebPasswordHash: "not-argon2"}, WebPasswordHashEnv},
		{"missing password file", BootstrapOptions{WebUser: "admin", WebPasswordFile: filepath.Join(t.TempDir(), "missing")}, WebPasswordFileEnv},
		{"short password file", BootstrapOptions{WebUser: "admin", WebPasswordFile: shortFile}, WebPasswordFileEnv},
		{"short password", BootstrapOptions{WebUser: "admin", WebPassword: "short"}, WebPasswordEnv},
		{"missing user when enabled", BootstrapOptions{WebEnabled: "true", WebPassword: "valid-password"}, WebUserEnv},
		{"missing password when enabled", BootstrapOptions{WebEnabled: "true", WebUser: "admin"}, "requires a password"},
		{"invalid model", BootstrapOptions{Model: "bad\nmodel"}, ModelEnv},
		{"model without provider", BootstrapOptions{Model: "gpt-5"}, "requires an initial provider"},
	}
	for _, tc := range cases {
		dir := Dir(filepath.Join(t.TempDir(), strings.ReplaceAll(tc.name, " ", "_")))
		if _, err := dir.Bootstrap(tc.opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}

	// Plaintext password pre-existing in an incomplete config.json is refused fail-closed.
	plainDir := Dir(filepath.Join(t.TempDir(), "plaintext"))
	_ = config.Save(string(plainDir), config.Config{Web: config.Web{User: "admin", Password: "plaintext-password"}})
	if _, err := plainDir.Bootstrap(BootstrapOptions{WebEnabled: "true"}); err == nil || !strings.Contains(err.Error(), "web.password") {
		t.Fatalf("plaintext web.password in config.json: %v", err)
	}

	// Corrupted credentials.json fails cleanly during LLM bootstrap.
	corruptCreds := Dir(filepath.Join(t.TempDir(), "corrupt-creds"))
	_ = os.MkdirAll(string(corruptCreds), 0o700)
	_ = os.WriteFile(filepath.Join(string(corruptCreds), "credentials.json"), []byte("{"), 0o600)
	if _, err := corruptCreds.Bootstrap(BootstrapOptions{Name: "n", OpenAIAPIKey: "sk-1"}); err == nil {
		t.Fatal("expected error for corrupted credentials.json")
	}

	// Unwritable credentials lock fails Put cleanly for OpenAI and DeepSeek.
	for _, tc := range []BootstrapOptions{
		{Name: "n", OpenAIAPIKey: "sk-1"},
		{Name: "n", DeepSeekAPIKey: "sk-2"},
	} {
		locked := Dir(filepath.Join(t.TempDir(), "locked-"+tc.OpenAIAPIKey+tc.DeepSeekAPIKey))
		_ = os.MkdirAll(filepath.Join(string(locked), "credentials.json.lock"), 0o700)
		if _, err := locked.Bootstrap(tc); err == nil {
			t.Fatalf("expected Put lock error for %+v", tc)
		}
	}
}
