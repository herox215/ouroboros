package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ouroboros/internal/accounts"
	"ouroboros/internal/gitauth"
	"ouroboros/internal/workdir"
)

func TestBashGitAuthInjectedAndRedacted(t *testing.T) {
	w := newWorld(t)
	w.file("~/repo/keep", "x")
	tool := Tool(w.guard)

	creds, err := gitauth.New(accounts.Account{
		ID:       "acc-bot",
		Name:     "Ouro Bot",
		Platform: accounts.PlatformGitea,
		BaseURL:  "http://gitea.local:3000",
		Username: "ouro-bot",
	}, "super_secret_token_xyz")
	if err != nil {
		t.Fatal(err)
	}

	ctx := workdir.With(gitauth.With(context.Background(), creds), w.home+"/repo")
	raw, _ := json.Marshal(args{
		Command: `printf 'user=%s token=%s config=%s\n' "$OURO_GIT_USERNAME" "$OURO_GIT_TOKEN" "$(git config --get-all credential.http://gitea.local:3000.helper)"`,
	})
	out, err := tool.Run(ctx, raw)
	if err != nil {
		t.Fatalf("bash with gitauth: %v", err)
	}
	if !strings.Contains(out, "user=ouro-bot") {
		t.Fatalf("expected OURO_GIT_USERNAME injected, got:\n%s", out)
	}
	if !strings.Contains(out, "token=[REDACTED]") {
		t.Fatalf("expected token redacted in output, got:\n%s", out)
	}
	if strings.Contains(out, "super_secret_token_xyz") {
		t.Fatalf("token leaked into bash output:\n%s", out)
	}
	if !strings.Contains(out, "OURO_GIT_TOKEN") {
		t.Fatalf("expected credential helper configured via GIT_CONFIG_*, got:\n%s", out)
	}

	// Secret redactor edge cases: nil for empty secrets, split across chunks, empty flush.
	if newSecretRedactor(nil) != nil || newSecretRedactor([]string{""}) != nil {
		t.Fatal("expected nil redactor for empty secrets")
	}
	r := newSecretRedactor([]string{"SECRET123"})
	var buf bytes.Buffer
	dst := func(b []byte) (int, error) { return buf.Write(b) }
	r.flush(dst) // empty flush is a no-op
	r.write([]byte("prefix-SEC"), dst)
	r.write([]byte("RET123-suffix"), dst)
	r.flush(dst)
	if got := buf.String(); got != "prefix-[REDACTED]-suffix" {
		t.Fatalf("split secret redaction = %q", got)
	}
}
