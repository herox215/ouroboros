package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"golang.org/x/oauth2"

	"ouroboros/internal/config"
	"ouroboros/internal/home"
	"ouroboros/plugin"
)

type failingTokenSource struct{}

func (failingTokenSource) Token() (*oauth2.Token, error) {
	return nil, errors.New("token failed")
}

// TestOAuthTokenSourcesAndPersistence exercises authConfig secret reuse,
// InitialTokenSource, NewTokenSource, token renewal callbacks, saveToken, put
// updates, and persisted.Token error handling.
func TestOAuthTokenSourcesAndPersistence(t *testing.T) {
	if _, err := (&persisted{source: failingTokenSource{}}).Token(); err == nil {
		t.Fatal("persisted.Token ignored error")
	}

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "renewed-access",
			"refresh_token": "renewed-refresh",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	dir := home.Dir(t.TempDir())
	m := &manager{dir: dir, servers: map[string]*server{}, added: map[string]string{}}
	srvCfg := config.Server{URL: "https://example.com/mcp", ClientID: "same-id"}

	// First put creates the access; second put updates it in place (matching provider).
	m.put("jira", srvCfg, data{
		ClientID:      "same-id",
		TokenEndpoint: tokenSrv.URL,
		AuthStyle:     int(oauth2.AuthStyleAutoDetect),
		Scopes:        []string{"read"},
	}, stored{
		ClientSecret: "stored-secret",
		AccessToken:  "expired",
		Refresh:      "initial-refresh",
		Expiry:       time.Now().Add(-time.Hour),
	})
	m.put("jira", srvCfg, data{
		ClientID:      "same-id",
		TokenEndpoint: tokenSrv.URL,
		AuthStyle:     int(oauth2.AuthStyleAutoDetect),
		Scopes:        []string{"read"},
	}, stored{
		ClientSecret: "stored-secret",
		AccessToken:  "expired",
		Refresh:      "initial-refresh",
		Expiry:       time.Now().Add(-time.Hour),
	})

	st := &server{name: "jira", cfg: srvCfg}
	ac, err := m.authConfig(st, signIn{})
	if err != nil {
		t.Fatalf("authConfig: %v", err)
	}
	if ac.PreregisteredClient == nil || ac.PreregisteredClient.ClientSecretAuth == nil ||
		ac.PreregisteredClient.ClientSecretAuth.ClientSecret != "stored-secret" {
		t.Fatalf("stored secret was not reused: %+v", ac.PreregisteredClient)
	}
	if ac.InitialTokenSource == nil {
		t.Fatal("InitialTokenSource was nil")
	}
	tok, err := ac.InitialTokenSource.Token()
	if err != nil || tok.AccessToken != "renewed-access" {
		t.Fatalf("InitialTokenSource.Token = %+v, %v", tok, err)
	}

	// NewTokenSource saves initial token and refreshes when expired.
	oauthConf := &oauth2.Config{
		ClientID:     "new-id",
		ClientSecret: "new-secret",
		RedirectURL:  redirectURL,
		Scopes:       []string{"read", "write"},
		Endpoint:     oauth2.Endpoint{TokenURL: tokenSrv.URL, AuthStyle: oauth2.AuthStyleInHeader},
	}
	ts, err := ac.NewTokenSource(context.Background(), oauthConf, &oauth2.Token{
		AccessToken:  "expired-2",
		RefreshToken: "refresh-2",
		Expiry:       time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("NewTokenSource: %v", err)
	}
	tok2, err := ts.Token()
	if err != nil || tok2.AccessToken != "renewed-access" {
		t.Fatalf("NewTokenSource refreshed Token = %+v, %v", tok2, err)
	}
}

// TestForgetAndRevokeBranches exercises forget when gone or corrupt, revoke
// without token/endpoint, discovery via protected resource metadata, and error
// paths in revocationEndpoint and HTTP revocation.
func TestForgetAndRevokeBranches(t *testing.T) {
	dir := home.Dir(t.TempDir())
	m := &manager{dir: dir, servers: map[string]*server{}, added: map[string]string{}}

	// Forget when no credentials exist returns nil.
	if err := m.forget(context.Background(), "missing"); err != nil {
		t.Fatalf("forget missing: %v", err)
	}

	// Forget when credentials have no token skips revocation cleanly.
	m.put("notoken", config.Server{URL: "https://example.com/mcp"}, data{}, stored{Env: map[string]string{"K": "V"}})
	if err := m.forget(context.Background(), "notoken"); err != nil {
		t.Fatalf("forget notoken: %v", err)
	}

	// Forget when token exists but neither endpoint nor URL is set skips revocation.
	if err := m.revoke(context.Background(), "nourl", data{}, stored{AccessToken: "tok"}); err != nil {
		t.Fatalf("revoke nourl: %v", err)
	}

	// Revocation discovery via protected resource metadata, and auth server without revocation_endpoint.
	var issuerBase string
	issuerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerBase,
				"authorization_endpoint":           issuerBase + "/authorize",
				"token_endpoint":                   issuerBase + "/token",
				"response_types_supported":         []string{"code"},
				"code_challenge_methods_supported": []string{"S256"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer issuerSrv.Close()
	issuerBase = issuerSrv.URL

	var resourceBase string
	resourceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              resourceBase + "/mcp",
				"authorization_servers": []string{issuerBase},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer resourceSrv.Close()
	resourceBase = resourceSrv.URL

	// Protected resource metadata points to issuerSrv, which has no revocation_endpoint -> "".
	if err := m.revoke(context.Background(), "prm", data{URL: resourceBase + "/mcp"}, stored{AccessToken: "tok"}); err != nil {
		t.Fatalf("revoke via PRM without revocation_endpoint: %v", err)
	}

	// revocationEndpoint when server returns 404 everywhere -> asm == nil -> "", nil.
	notFoundSrv := httptest.NewServer(http.NotFoundHandler())
	defer notFoundSrv.Close()
	if ep, err := revocationEndpoint(context.Background(), notFoundSrv.URL+"/mcp"); err != nil || ep != "" {
		t.Fatalf("revocationEndpoint 404 = %q, %v", ep, err)
	}

	// revocationEndpoint with malformed URL -> resourceMetadataURLs returns nil and url.Parse fails.
	if _, err := revocationEndpoint(context.Background(), "://bad"); err == nil {
		t.Fatal("revocationEndpoint malformed URL succeeded")
	}

	// revocationEndpoint when GetAuthServerMetadata fails (500 / invalid JSON).
	badMetaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer badMetaSrv.Close()
	if err := m.revoke(context.Background(), "badmeta", data{URL: badMetaSrv.URL + "/mcp"}, stored{AccessToken: "tok"}); err == nil {
		t.Fatal("revoke with failing metadata succeeded")
	}

	// revoke with malformed RevocationEndpoint fails http.NewRequestWithContext.
	if err := m.revoke(context.Background(), "badep", data{RevocationEndpoint: "://bad"}, stored{AccessToken: "tok"}); err == nil {
		t.Fatal("revoke with malformed endpoint succeeded")
	}

	// revoke when HTTP client Do fails (closed server).
	closedSrv := httptest.NewServer(http.NotFoundHandler())
	closedURL := closedSrv.URL
	closedSrv.Close()
	if err := m.revoke(context.Background(), "closed", data{RevocationEndpoint: closedURL}, stored{AccessToken: "tok"}); err == nil {
		t.Fatal("revoke against closed server succeeded")
	}

	// forget when credentials.json is corrupt returns the read error.
	badDir := home.Dir(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(badDir), "credentials.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&manager{dir: badDir}).forget(context.Background(), "jira"); err == nil {
		t.Fatal("forget with corrupt credentials succeeded")
	}
}

// TestFetcherListenerPasteTimeoutAndOpen exercises the local callback HTTP
// server, paste errors, context cancellation, signInTimeout, paste empty/EOF
// inputs, parsePasted malformed percent-encoding, and open across GOOS values.
func TestFetcherListenerPasteTimeoutAndOpen(t *testing.T) {
	oldListen, oldOpen, oldTimeout, oldGOOS := listen, openBrowser, signInTimeout, goos
	t.Cleanup(func() {
		listen, openBrowser, signInTimeout, goos = oldListen, oldOpen, oldTimeout, oldGOOS
	})

	m := &manager{dir: home.Dir(t.TempDir()), servers: map[string]*server{}, added: map[string]string{}}

	// 1. Live callback listener: 404 on wrong path, then success on /callback (plus extra calls to fill buffer).
	var callbackAddr string
	listen = func(network, _ string) (net.Listener, error) {
		ln, err := net.Listen(network, "127.0.0.1:0")
		if err == nil {
			callbackAddr = ln.Addr().String()
		}
		return ln, err
	}
	openBrowser = func(string) {
		resp404, err := http.Get("http://" + callbackAddr + "/other")
		if err == nil {
			resp404.Body.Close()
		}
		for range 3 {
			resp, err := http.Get("http://" + callbackAddr + "/callback?code=okcode&state=st")
			if err == nil {
				resp.Body.Close()
			}
		}
	}
	res, err := m.fetcher("jira", signIn{interactive: true})(context.Background(), &auth.AuthorizationArgs{URL: "https://example.com/auth"})
	if err != nil || res.Code != "okcode" {
		t.Fatalf("fetcher callback success = %+v, %v", res, err)
	}

	// 2. Live callback listener receiving an OAuth error query (plus extra calls to hit default branch).
	openBrowser = func(string) {
		for range 3 {
			resp, err := http.Get("http://" + callbackAddr + "/callback?error=access_denied")
			if err == nil {
				resp.Body.Close()
			}
		}
	}
	if _, err := m.fetcher("jira", signIn{interactive: true})(context.Background(), &auth.AuthorizationArgs{URL: "https://example.com/auth"}); err == nil {
		t.Fatal("fetcher callback error succeeded")
	}

	// 3. Paste returning an error when port is taken.
	listen = func(string, string) (net.Listener, error) { return nil, errors.New("taken") }
	openBrowser = func(string) {}
	_, err = m.fetcher("jira", signIn{
		interactive: true,
		paste:       func(string) (string, error) { return "", errors.New("paste aborted") },
	})(context.Background(), &auth.AuthorizationArgs{URL: "https://example.com/auth"})
	if err == nil || !strings.Contains(err.Error(), "paste aborted") {
		t.Fatalf("fetcher paste error = %v", err)
	}

	// 4. Context cancelled while waiting for callback.
	listen = func(network, _ string) (net.Listener, error) { return net.Listen(network, "127.0.0.1:0") }
	ctx, cancel := context.WithCancel(context.Background())
	openBrowser = func(string) { cancel() }
	if _, err := m.fetcher("jira", signIn{interactive: true})(ctx, &auth.AuthorizationArgs{URL: "https://example.com/auth"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("fetcher cancelled = %v, want context.Canceled", err)
	}

	// 5. Timeout while waiting for callback.
	signInTimeout = 10 * time.Millisecond
	openBrowser = func(string) {}
	if _, err := m.fetcher("jira", signIn{interactive: true})(context.Background(), &auth.AuthorizationArgs{URL: "https://example.com/auth"}); err == nil || !strings.Contains(err.Error(), "did not come back") {
		t.Fatalf("fetcher timeout = %v", err)
	}
	signInTimeout = oldTimeout

	// 6. paste: empty line prompt, then EOF error.
	var out bytes.Buffer
	mConsole := &manager{console: plugin.NewConsole(plugin.Terminal{In: strings.NewReader("\n"), Out: &out})}
	if _, err := mConsole.paste("https://example.com/auth"); err == nil {
		t.Fatal("paste on EOF succeeded")
	}
	if !strings.Contains(out.String(), "Paste the whole address") {
		t.Fatalf("console output = %q", out.String())
	}

	// 7. parsePasted: malformed percent escape triggers url.ParseQuery error.
	if _, err := parsePasted("code=%zz"); err == nil || !strings.Contains(err.Error(), "the pasted address") {
		t.Fatalf("parsePasted(%%zz) = %v", err)
	}

	// 8. open: fake PATH binaries for darwin, windows, linux, and empty PATH so Start fails cleanly.
	binDir := t.TempDir()
	for _, prog := range []string{"open", "rundll32", "xdg-open"} {
		script := filepath.Join(binDir, prog)
		if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	for _, sys := range []string{"darwin", "windows", "linux"} {
		goos = sys
		open("https://example.com")
	}
	t.Setenv("PATH", t.TempDir())
	goos = "linux"
	open("https://example.com")
}
