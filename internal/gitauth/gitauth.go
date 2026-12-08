// Package gitauth provides process-environment Git HTTP/HTTPS authentication
// backed by verified forge platform accounts (Gitea, GitHub, GitLab), without
// writing tokens to .git/config, remote URLs, workspace files, or logs.
package gitauth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"ouroboros/internal/accounts"
)

// Environment variable names passed to child git processes.
const (
	EnvUsername = "OURO_GIT_USERNAME"
	EnvToken    = "OURO_GIT_TOKEN"
)

// inlineCredentialHelper is an inline POSIX sh Git credential helper that
// answers only "get" using the process-scoped environment variables and ignores
// "store" and "erase" so nothing is ever written to disk.
const inlineCredentialHelper = `!f() { [ "$1" = get ] && printf 'username=%s\npassword=%s\n' "$` + EnvUsername + `" "$` + EnvToken + `"; }; f`

// Credentials holds non-persistent Git HTTP/HTTPS authentication details for a
// single verified forge account.
type Credentials struct {
	Platform    string `json:"platform"`
	BaseURL     string `json:"base_url"`
	GitBaseURL  string `json:"git_base_url"`
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
	Username    string `json:"username"`
	Token       string `json:"-"`
}

// String formats c without ever revealing its secret token.
func (c Credentials) String() string {
	label := c.AccountLabel()
	if c.GitBaseURL == "" {
		return label
	}
	return fmt.Sprintf("%s (%s)", label, c.GitBaseURL)
}

// GoString formats c for %#v without ever revealing its secret token.
func (c Credentials) GoString() string {
	return fmt.Sprintf("gitauth.Credentials{Platform:%q, BaseURL:%q, GitBaseURL:%q, AccountID:%q, AccountName:%q, Username:%q, Token:\"[REDACTED]\"}",
		c.Platform, c.BaseURL, c.GitBaseURL, c.AccountID, c.AccountName, c.Username)
}

// AccountLabel returns a human-readable identifier for the account (without token).
func (c Credentials) AccountLabel() string {
	name := strings.TrimSpace(c.AccountName)
	user := strings.TrimPrefix(strings.TrimSpace(c.Username), "@")
	id := strings.TrimSpace(c.AccountID)
	switch {
	case name != "" && user != "":
		return fmt.Sprintf("%s (@%s, id=%s)", name, user, id)
	case user != "":
		return fmt.Sprintf("@%s (id=%s)", user, id)
	case name != "":
		return fmt.Sprintf("%s (id=%s)", name, id)
	case id != "":
		return "account " + id
	default:
		return "unknown account"
	}
}

// New constructs validated Git credentials for acc and token. It fails closed
// if platform, baseURL, or token is missing or invalid.
func New(acc accounts.Account, token string) (*Credentials, error) {
	platform := strings.ToLower(strings.TrimSpace(acc.Platform))
	normBase, err := accounts.NormalizeBaseURL(platform, acc.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("gitauth: %w", err)
	}
	gitBase := GitBaseURL(platform, normBase)
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil, fmt.Errorf("gitauth: missing token for account %q on %s (%s)", acc.ID, platform, gitBase)
	}
	return &Credentials{
		Platform:    platform,
		BaseURL:     normBase,
		GitBaseURL:  gitBase,
		AccountID:   strings.TrimSpace(acc.ID),
		AccountName: strings.TrimSpace(acc.Name),
		Username:    strings.TrimPrefix(strings.TrimSpace(acc.Username), "@"),
		Token:       tok,
	}, nil
}

// GitBaseURL derives the HTTP/HTTPS Git origin base URL from a forge platform
// and its API base URL (for example, https://api.github.com -> https://github.com).
func GitBaseURL(platform, baseURL string) string {
	p := strings.ToLower(strings.TrimSpace(platform))
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	switch p {
	case accounts.PlatformGitHub:
		if base == "" || strings.EqualFold(base, accounts.DefaultGitHubBaseURL) {
			return "https://github.com"
		}
		if trimmed, ok := strings.CutSuffix(base, "/api/v3"); ok {
			return trimmed
		}
		return base
	case accounts.PlatformGitLab:
		if base == "" {
			return accounts.DefaultGitLabBaseURL
		}
		return base
	default:
		return base
	}
}

// CloneURL returns the HTTP/HTTPS Git clone URL for platform, baseURL, and repo
// without embedding any credentials.
func CloneURL(platform, baseURL, repo string) string {
	r := strings.TrimLeft(strings.TrimSpace(repo), "/")
	if r == "" {
		return ""
	}
	base := GitBaseURL(platform, baseURL)
	if base == "" {
		return ""
	}
	if !strings.HasSuffix(r, ".git") {
		r += ".git"
	}
	return base + "/" + r
}

// GitUsername returns the HTTP Basic Auth username expected by c.Platform.
func (c *Credentials) GitUsername() string {
	switch c.Platform {
	case accounts.PlatformGitHub:
		return "x-access-token"
	case accounts.PlatformGitLab:
		return "oauth2"
	default:
		if c.Username != "" {
			return c.Username
		}
		return "x-token"
	}
}

// Env appends process-scoped Git credential configuration to baseEnv.
// If c is nil or incomplete, baseEnv is returned unchanged.
// Pre-existing GIT_CONFIG_* entries in baseEnv are preserved.
func (c *Credentials) Env(baseEnv []string) []string {
	if c == nil || c.Token == "" || c.GitBaseURL == "" {
		return baseEnv
	}

	type kv struct{ k, v string }
	scope := "credential." + c.GitBaseURL
	entries := []kv{
		// Clear any host/container credential helper for this origin first.
		{scope + ".helper", ""},
		{scope + ".helper", inlineCredentialHelper},
	}
	if u, err := url.Parse(c.GitBaseURL); err == nil && u.Path != "" {
		entries = append(entries, kv{scope + ".useHttpPath", "true"})
	}

	count := 0
	out := make([]string, 0, len(baseEnv)+len(entries)*2+4)
	for _, item := range baseEnv {
		name, val, _ := strings.Cut(item, "=")
		switch name {
		case "GIT_CONFIG_COUNT":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				count = n
			}
			continue
		case "GIT_TERMINAL_PROMPT", EnvUsername, EnvToken:
			continue
		}
		out = append(out, item)
	}

	for _, e := range entries {
		out = append(out,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", count, e.k),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", count, e.v),
		)
		count++
	}
	out = append(out,
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", count),
		"GIT_TERMINAL_PROMPT=0",
		EnvUsername+"="+c.GitUsername(),
		EnvToken+"="+c.Token,
	)
	return out
}

// Secrets returns the non-empty secret strings associated with c that must
// never appear in logs, output, or error messages.
func (c *Credentials) Secrets() []string {
	if c == nil || c.Token == "" {
		return nil
	}
	secrets := []string{c.Token}
	if escaped := url.QueryEscape(c.Token); escaped != c.Token {
		secrets = append(secrets, escaped)
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(c.GitUsername() + ":" + c.Token))
	secrets = append(secrets, b64)
	return secrets
}

// Redact replaces every non-empty secret in text with "[REDACTED]".
func Redact(text string, secrets ...string) string {
	for _, s := range secrets {
		if s == "" {
			continue
		}
		text = strings.ReplaceAll(text, s, "[REDACTED]")
	}
	return text
}

var httpStatusRE = regexp.MustCompile(`(?i)(?:returned error:|HTTP)\s+(\d{3})\b`)

// HTTPStatus extracts an HTTP status code from a Git error message when
// present (mapping Git's "Authentication failed" to 401).
func HTTPStatus(msg string) int {
	if m := httpStatusRE.FindStringSubmatch(msg); len(m) == 2 {
		if code, err := strconv.Atoi(m[1]); err == nil && code >= 100 && code <= 599 {
			return code
		}
	}
	if strings.Contains(strings.ToLower(msg), "authentication failed") {
		return 401
	}
	return 0
}

// WrapError wraps a Git operation error with clear fail-closed context
// (account, base URL, HTTP status when present) and guarantees the secret token
// never appears in the returned error.
func WrapError(op string, creds *Credentials, err error) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	if creds != nil {
		raw = Redact(raw, creds.Secrets()...)
	}
	status := HTTPStatus(raw)
	var details []string
	if creds != nil {
		details = append(details, "account="+creds.AccountLabel())
		if creds.GitBaseURL != "" {
			details = append(details, "base_url="+creds.GitBaseURL)
		}
	}
	if status != 0 {
		details = append(details, fmt.Sprintf("HTTP %d", status))
	}
	if len(details) == 0 {
		return fmt.Errorf("%s: %s", op, raw)
	}
	return fmt.Errorf("%s (%s): %s", op, strings.Join(details, ", "), raw)
}

type ctxKey struct{}

// With attaches Git credentials to ctx for child shell/git executions in a
// session. Passing nil clears any inherited credentials.
func With(ctx context.Context, creds *Credentials) context.Context {
	return context.WithValue(ctx, ctxKey{}, creds)
}

// Of retrieves the Git credentials attached to ctx, or nil if none.
func Of(ctx context.Context) *Credentials {
	c, _ := ctx.Value(ctxKey{}).(*Credentials)
	return c
}

// ErrMissingAccount is returned when a remote Git operation cannot resolve a
// matching forge account.
var ErrMissingAccount = errors.New("missing forge account for git access")
