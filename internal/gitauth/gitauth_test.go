package gitauth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"ouroboros/internal/accounts"
)

func TestCredentialsAndHelpers(t *testing.T) {
	// New validation failures.
	if _, err := New(accounts.Account{ID: "a1", Platform: "bitbucket", BaseURL: "https://bb.example"}, "tok"); err == nil {
		t.Fatal("expected invalid platform error")
	}
	if _, err := New(accounts.Account{ID: "a1", Platform: accounts.PlatformGitea, BaseURL: "http://gitea.local:3000"}, "   "); err == nil {
		t.Fatal("expected missing token error")
	}

	// Valid accounts for all three forges.
	gt, err := New(accounts.Account{ID: "gt-1", Name: "Ouro Bot", Platform: accounts.PlatformGitea, BaseURL: "http://delphi:3000/", Username: "@ouro-bot"}, "gt+sec/ret=")
	if err != nil {
		t.Fatalf("New gitea: %v", err)
	}
	if gt.GitUsername() != "ouro-bot" || gt.GitBaseURL != "http://delphi:3000" {
		t.Fatalf("unexpected gitea creds: %#v", gt)
	}
	if strings.Contains(gt.String(), "gt+sec/ret=") || strings.Contains(gt.GoString(), "gt+sec/ret=") {
		t.Fatalf("String/GoString leaked token: %s / %s", gt.String(), gt.GoString())
	}

	gh, err := New(accounts.Account{ID: "gh-1", Platform: accounts.PlatformGitHub, BaseURL: "", Username: "gh-bot"}, "ghp_secret")
	if err != nil {
		t.Fatalf("New github: %v", err)
	}
	if gh.GitUsername() != "x-access-token" || gh.GitBaseURL != "https://github.com" {
		t.Fatalf("unexpected github creds: %#v", gh)
	}

	gl, err := New(accounts.Account{ID: "gl-1", Platform: accounts.PlatformGitLab, BaseURL: "", Username: "gl-bot"}, "glpat_secret")
	if err != nil {
		t.Fatalf("New gitlab: %v", err)
	}
	if gl.GitUsername() != "oauth2" || gl.GitBaseURL != "https://gitlab.com" {
		t.Fatalf("unexpected gitlab creds: %#v", gl)
	}

	// Gitea fallback username when empty.
	gtNoUser := &Credentials{Platform: accounts.PlatformGitea}
	if got := gtNoUser.GitUsername(); got != "x-token" {
		t.Fatalf("expected x-token fallback, got %q", got)
	}

	// AccountLabel & String variants.
	cases := []struct {
		c    Credentials
		want string
	}{
		{Credentials{AccountName: "Bot", Username: "bot", AccountID: "1"}, "Bot (@bot, id=1)"},
		{Credentials{Username: "bot", AccountID: "2"}, "@bot (id=2)"},
		{Credentials{AccountName: "Bot", AccountID: "3"}, "Bot (id=3)"},
		{Credentials{AccountID: "4"}, "account 4"},
		{Credentials{}, "unknown account"},
	}
	for _, tc := range cases {
		if got := tc.c.AccountLabel(); got != tc.want {
			t.Errorf("AccountLabel(%#v) = %q, want %q", tc.c, got, tc.want)
		}
	}
	if got := (Credentials{AccountID: "4"}).String(); got != "account 4" {
		t.Fatalf("String without base url = %q", got)
	}

	// GitBaseURL & CloneURL variants.
	if got := GitBaseURL(accounts.PlatformGitHub, ""); got != "https://github.com" {
		t.Fatalf("github empty = %q", got)
	}
	if got := GitBaseURL(accounts.PlatformGitHub, "https://ghe.example.com/api/v3/"); got != "https://ghe.example.com" {
		t.Fatalf("ghe /api/v3 = %q", got)
	}
	if got := GitBaseURL(accounts.PlatformGitHub, "http://127.0.0.1:9999"); got != "http://127.0.0.1:9999" {
		t.Fatalf("github custom = %q", got)
	}
	if got := GitBaseURL(accounts.PlatformGitLab, ""); got != accounts.DefaultGitLabBaseURL {
		t.Fatalf("gitlab empty = %q", got)
	}
	if got := GitBaseURL(accounts.PlatformGitLab, "https://gl.example.com/"); got != "https://gl.example.com" {
		t.Fatalf("gitlab custom = %q", got)
	}
	if got := CloneURL(accounts.PlatformGitea, "http://delphi:3000", ""); got != "" {
		t.Fatalf("empty repo should give empty clone url, got %q", got)
	}
	if got := CloneURL(accounts.PlatformGitea, "", "owner/repo"); got != "" {
		t.Fatalf("empty base should give empty clone url, got %q", got)
	}
	if got := CloneURL(accounts.PlatformGitea, "http://delphi:3000", "owner/repo.git"); got != "http://delphi:3000/owner/repo.git" {
		t.Fatalf("clone url with .git = %q", got)
	}
	if got := CloneURL(accounts.PlatformGitHub, "", "owner/repo"); got != "https://github.com/owner/repo.git" {
		t.Fatalf("github clone url = %q", got)
	}

	// Env merging, subpath useHttpPath, and nil/empty behavior.
	base := []string{"FOO=bar"}
	if got := (*Credentials)(nil).Env(base); len(got) != 1 || got[0] != "FOO=bar" {
		t.Fatalf("nil Env mutated base: %v", got)
	}
	subCreds, err := New(accounts.Account{ID: "s1", Platform: accounts.PlatformGitea, BaseURL: "https://host.example/gitea", Username: "bot"}, "subtok")
	if err != nil {
		t.Fatal(err)
	}
	env := subCreds.Env([]string{
		"PATH=/usr/bin",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.autocrlf",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_TERMINAL_PROMPT=1",
		EnvUsername + "=old",
		EnvToken + "=oldtok",
	})
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=core.autocrlf",
		"GIT_CONFIG_KEY_1=credential.https://host.example/gitea.helper",
		"GIT_CONFIG_KEY_3=credential.https://host.example/gitea.useHttpPath",
		"GIT_CONFIG_VALUE_3=true",
		"GIT_TERMINAL_PROMPT=0",
		EnvUsername + "=bot",
		EnvToken + "=subtok",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("env missing %q:\n%s", want, joined)
		}
	}

	// Secrets & Redact.
	if got := (*Credentials)(nil).Secrets(); got != nil {
		t.Fatalf("nil Secrets = %v", got)
	}
	secrets := gt.Secrets()
	if len(secrets) < 3 {
		t.Fatalf("expected raw + escaped + b64 secrets, got %d", len(secrets))
	}
	b64 := base64.StdEncoding.EncodeToString([]byte("ouro-bot:gt+sec/ret="))
	redacted := Redact("raw=gt+sec/ret= b64="+b64, append([]string{""}, secrets...)...)
	if strings.Contains(redacted, "gt+sec/ret=") || strings.Contains(redacted, b64) {
		t.Fatalf("Redact failed: %s", redacted)
	}

	// HTTPStatus & WrapError.
	if HTTPStatus("The requested URL returned error: 403") != 403 {
		t.Fatal("expected 403")
	}
	if HTTPStatus("HTTP 502 Bad Gateway") != 502 {
		t.Fatal("expected 502")
	}
	if HTTPStatus("fatal: Authentication failed for 'http://x'") != 401 {
		t.Fatal("expected 401")
	}
	if HTTPStatus("exit status 1") != 0 {
		t.Fatal("expected 0")
	}
	if WrapError("clone", gt, nil) != nil {
		t.Fatal("expected nil on nil error")
	}
	plainErr := WrapError("clone", nil, errors.New("boom"))
	if plainErr.Error() != "clone: boom" {
		t.Fatalf("plain WrapError = %q", plainErr)
	}
	wrapped := WrapError("clone", gt, fmt.Errorf("fatal: Authentication failed with gt+sec/ret="))
	if strings.Contains(wrapped.Error(), "gt+sec/ret=") {
		t.Fatalf("WrapError leaked token: %s", wrapped)
	}
	for _, want := range []string{"Ouro Bot", "@ouro-bot", "http://delphi:3000", "HTTP 401"} {
		if !strings.Contains(wrapped.Error(), want) {
			t.Errorf("WrapError missing %q: %s", want, wrapped)
		}
	}

	// Context propagation.
	ctx := context.Background()
	if Of(ctx) != nil {
		t.Fatal("expected nil from empty ctx")
	}
	ctx = With(ctx, gt)
	if Of(ctx) != gt {
		t.Fatal("expected gt from ctx")
	}
	if Of(With(ctx, nil)) != nil {
		t.Fatal("expected nil after clearing ctx")
	}
}

// TestSmartHTTPCloneFetchPushAllForges verifies real git clone, fetch, and push
// over Smart HTTP using gitauth.Credentials for gitea, github, and gitlab,
// verifying separate read_account vs actor push credentials, fail-closed 401/403
// errors, and zero token persistence on disk.
func TestSmartHTTPCloneFetchPushAllForges(t *testing.T) {
	execPathOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	httpBackend := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")
	if _, err := os.Stat(httpBackend); err != nil {
		t.Fatalf("git-http-backend not found at %s: %v", httpBackend, err)
	}

	type forgeCase struct {
		platform   string
		readUser   string
		readToken  string
		writeUser  string
		writeToken string
		wantReadU  string
		wantWriteU string
	}
	cases := []forgeCase{
		{
			platform: accounts.PlatformGitea,
			readUser: "reader-bot", readToken: "gt_read_secret_123",
			writeUser: "ouro-bot", writeToken: "gt_write_secret_456",
			wantReadU: "reader-bot", wantWriteU: "ouro-bot",
		},
		{
			platform: accounts.PlatformGitHub,
			readUser: "gh-reader", readToken: "ghp_read_secret_123",
			writeUser: "gh-writer", writeToken: "ghp_write_secret_456",
			wantReadU: "x-access-token", wantWriteU: "x-access-token",
		},
		{
			platform: accounts.PlatformGitLab,
			readUser: "gl-reader", readToken: "glpat_read_secret_123",
			writeUser: "gl-writer", writeToken: "glpat_write_secret_456",
			wantReadU: "oauth2", wantWriteU: "oauth2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.platform, func(t *testing.T) {
			root := t.TempDir()
			bareRepo := filepath.Join(root, "owner", "repo.git")
			if err := os.MkdirAll(filepath.Dir(bareRepo), 0o755); err != nil {
				t.Fatal(err)
			}
			runGit := func(dir string, extraEnv []string, args ...string) (string, error) {
				cmd := exec.Command("git", args...)
				if dir != "" {
					cmd.Dir = dir
				}
				baseEnv := append(os.Environ(),
					"GIT_AUTHOR_NAME=Test",
					"GIT_AUTHOR_EMAIL=test@example.com",
					"GIT_COMMITTER_NAME=Test",
					"GIT_COMMITTER_EMAIL=test@example.com",
					"GIT_TERMINAL_PROMPT=0",
				)
				cmd.Env = append(baseEnv, extraEnv...)
				out, err := cmd.CombinedOutput()
				return strings.TrimSpace(string(out)), err
			}
			if out, err := runGit("", nil, "init", "--bare", "--initial-branch=main", bareRepo); err != nil {
				t.Fatalf("init bare: %v: %s", err, out)
			}
			// Seed initial commit directly into bare repo.
			seed := filepath.Join(root, "seed")
			if out, err := runGit("", nil, "clone", bareRepo, seed); err != nil {
				t.Fatalf("seed clone: %v: %s", err, out)
			}
			_ = os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644)
			if out, err := runGit(seed, nil, "add", "."); err != nil {
				t.Fatalf("seed add: %v: %s", err, out)
			}
			if out, err := runGit(seed, nil, "commit", "-m", "init"); err != nil {
				t.Fatalf("seed commit: %v: %s", err, out)
			}
			if out, err := runGit(seed, nil, "push", "-u", "origin", "main"); err != nil {
				t.Fatalf("seed push: %v: %s", err, out)
			}
			if out, err := runGit(bareRepo, nil, "symbolic-ref", "HEAD", "refs/heads/main"); err != nil {
				t.Fatalf("symbolic-ref: %v: %s", err, out)
			}
			if out, err := runGit(bareRepo, nil, "config", "http.receivepack", "true"); err != nil {
				t.Fatalf("config receivepack: %v: %s", err, out)
			}

			var mu sync.Mutex
			var seenReads, seenWrites []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, pass, ok := r.BasicAuth()
				isPush := strings.Contains(r.URL.RawQuery, "git-receive-pack") || strings.HasSuffix(r.URL.Path, "/git-receive-pack")
				if !ok {
					w.Header().Set("WWW-Authenticate", `Basic realm="mock-forge"`)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				mu.Lock()
				if isPush {
					seenWrites = append(seenWrites, user)
					mu.Unlock()
					if user != tc.wantWriteU || pass != tc.writeToken {
						http.Error(w, "forbidden", http.StatusForbidden)
						return
					}
				} else {
					seenReads = append(seenReads, user)
					mu.Unlock()
					if (user != tc.wantReadU || pass != tc.readToken) && (user != tc.wantWriteU || pass != tc.writeToken) {
						w.Header().Set("WWW-Authenticate", `Basic realm="mock-forge"`)
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
				}
				h := &cgi.Handler{
					Path: httpBackend,
					Env: []string{
						"GIT_PROJECT_ROOT=" + root,
						"GIT_HTTP_EXPORT_ALL=1",
					},
				}
				h.ServeHTTP(w, r)
			}))
			defer srv.Close()

			readCreds, err := New(accounts.Account{
				ID: "acc-read", Name: "Reader", Platform: tc.platform, BaseURL: srv.URL, Username: tc.readUser,
			}, tc.readToken)
			if err != nil {
				t.Fatal(err)
			}
			writeCreds, err := New(accounts.Account{
				ID: "acc-write", Name: "Writer", Platform: tc.platform, BaseURL: srv.URL, Username: tc.writeUser,
			}, tc.writeToken)
			if err != nil {
				t.Fatal(err)
			}
			badCreds, err := New(accounts.Account{
				ID: "acc-bad", Name: "Bad", Platform: tc.platform, BaseURL: srv.URL, Username: tc.readUser,
			}, "wrong_secret_token_999")
			if err != nil {
				t.Fatal(err)
			}

			cloneURL := CloneURL(tc.platform, srv.URL, "owner/repo")

			// 1. Bad token fails closed with clear error and no token leak.
			badDir := filepath.Join(root, "bad-clone")
			out, err := runGit("", badCreds.Env(nil), "clone", cloneURL, badDir)
			if err == nil {
				t.Fatalf("expected clone with bad token to fail, output: %s", out)
			}
			wrapped := WrapError("clone", badCreds, fmt.Errorf("%v: %s", err, out))
			if strings.Contains(wrapped.Error(), "wrong_secret_token_999") {
				t.Fatalf("token leaked in error: %s", wrapped)
			}
			if !strings.Contains(wrapped.Error(), "acc-bad") || !strings.Contains(wrapped.Error(), srv.URL) || !strings.Contains(wrapped.Error(), "HTTP 401") {
				t.Fatalf("expected account, base_url, HTTP 401 in error: %s", wrapped)
			}

			// 2. Clone and fetch succeed with read_account.
			workDir := filepath.Join(root, "cloned")
			if out, err := runGit("", readCreds.Env(nil), "clone", cloneURL, workDir); err != nil {
				t.Fatalf("clone with read_account failed: %v: %s", err, out)
			}
			if out, err := runGit(workDir, readCreds.Env(nil), "fetch", "--prune"); err != nil {
				t.Fatalf("fetch with read_account failed: %v: %s", err, out)
			}

			// 3. Push with read_account is rejected (403), push with actor writeCreds succeeds!
			if out, err := runGit(workDir, nil, "checkout", "-b", "ouro/ticket-1"); err != nil {
				t.Fatalf("checkout: %v: %s", err, out)
			}
			_ = os.WriteFile(filepath.Join(workDir, "change.txt"), []byte("done\n"), 0o644)
			if out, err := runGit(workDir, nil, "add", "."); err != nil {
				t.Fatalf("add: %v: %s", err, out)
			}
			if out, err := runGit(workDir, nil, "commit", "-m", "feat"); err != nil {
				t.Fatalf("commit: %v: %s", err, out)
			}
			if out, err := runGit(workDir, readCreds.Env(nil), "push", "-u", "origin", "ouro/ticket-1"); err == nil {
				t.Fatalf("expected push with read-only account to fail, output: %s", out)
			} else {
				wErr := WrapError("push", readCreds, fmt.Errorf("%v: %s", err, out))
				if !strings.Contains(wErr.Error(), "HTTP 403") || strings.Contains(wErr.Error(), tc.readToken) {
					t.Fatalf("unexpected push 403 error: %s", wErr)
				}
			}
			if out, err := runGit(workDir, writeCreds.Env(nil), "push", "-u", "origin", "ouro/ticket-1"); err != nil {
				t.Fatalf("push with actor account failed: %v: %s", err, out)
			}

			// 4. Verify tokens NEVER appear in .git/config, remote URLs, or any file under workDir.
			remoteOut, err := runGit(workDir, nil, "remote", "-v")
			if err != nil {
				t.Fatalf("remote -v: %v", err)
			}
			for _, tok := range []string{tc.readToken, tc.writeToken} {
				if strings.Contains(remoteOut, tok) {
					t.Fatalf("token %q found in remote URLs: %s", tok, remoteOut)
				}
			}
			err = filepath.WalkDir(workDir, func(path string, d os.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for _, tok := range []string{tc.readToken, tc.writeToken} {
					if strings.Contains(string(b), tok) {
						t.Errorf("token %q persisted in file %s", tok, path)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(seenReads) == 0 || seenReads[len(seenReads)-1] != tc.wantReadU {
				t.Fatalf("expected read user %q, got %v", tc.wantReadU, seenReads)
			}
			if len(seenWrites) == 0 || seenWrites[len(seenWrites)-1] != tc.wantWriteU {
				t.Fatalf("expected write user %q, got %v", tc.wantWriteU, seenWrites)
			}
		})
	}
}
