package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"ouroboros/internal/credentials"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errReader) Close() error             { return nil }

func TestNormalizeBaseURL(t *testing.T) {
	tests := []struct {
		platform string
		raw      string
		want     string
		wantErr  bool
	}{
		{PlatformGitHub, "", DefaultGitHubBaseURL, false},
		{PlatformGitLab, "", DefaultGitLabBaseURL, false},
		{PlatformGitea, "", "", true},
		{"bitbucket", "https://api.bitbucket.org", "", true},
		{PlatformGitea, " HTTPS://GITEA.EXAMPLE.COM/sub/// ", "https://gitea.example.com/sub", false},
		{PlatformGitHub, "https://github.enterprise.local/api/v3/", "https://github.enterprise.local/api/v3", false},
		{PlatformGitLab, "http://gitlab.local:8080/", "http://gitlab.local:8080", false},
		{PlatformGitea, "http://[::1", "", true},
		{PlatformGitea, "ftp://gitea.example.com", "", true},
		{PlatformGitea, "https://", "", true},
		{PlatformGitea, "https://gitea.example.com?foo=bar", "", true},
		{PlatformGitea, "https://gitea.example.com#frag", "", true},
	}
	for _, tc := range tests {
		got, err := NormalizeBaseURL(tc.platform, tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("NormalizeBaseURL(%q, %q) = %q, want error", tc.platform, tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeBaseURL(%q, %q) = (%q, %v), want (%q, nil)", tc.platform, tc.raw, got, err, tc.want)
		}
	}
}

func TestVerifyAllPlatforms(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user":
			if r.Header.Get("Authorization") != "token gitea-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":42,"login":"@alice","full_name":"Alice Gitea"}`))
		case "/gitea-fallback/api/v1/user":
			if r.Header.Get("Authorization") != "token gitea-tok2" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"id":"99","username":"bob","full_name":"Bob Gitea"}`))
		case "/user":
			if r.Header.Get("Authorization") != "Bearer gh-tok" ||
				r.Header.Get("Accept") != "application/vnd.github+json" ||
				r.Header.Get("User-Agent") != "ouroboros" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":7,"login":"octocat","name":"The Octocat"}`))
		case "/api/v4/user":
			if r.Header.Get("PRIVATE-TOKEN") != "gl-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":101,"username":"gluser","name":"GitLab User"}`))
		case "/bad-status/user":
			w.WriteHeader(http.StatusInternalServerError)
		case "/bad-json/user":
			_, _ = w.Write([]byte(`{not json`))
		case "/bad-id/user":
			_, _ = w.Write([]byte(`{"id":true,"login":"x"}`))
		case "/incomplete/user":
			_, _ = w.Write([]byte(`{"id":5,"login":""}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	// Gitea with login + numeric id + leading @ stripped
	id, err := VerifyWithClient(ctx, srv.Client(), PlatformGitea, srv.URL+"/", "gitea-tok")
	if err != nil {
		t.Fatalf("gitea verify: %v", err)
	}
	if id != (Identity{Platform: PlatformGitea, BaseURL: srv.URL, UserID: "42", Username: "alice", DisplayName: "Alice Gitea"}) {
		t.Fatalf("unexpected gitea identity: %+v", id)
	}

	// Gitea fallback username + string id
	id, err = VerifyWithClient(ctx, srv.Client(), PlatformGitea, srv.URL+"/gitea-fallback/", "gitea-tok2")
	if err != nil || id.UserID != "99" || id.Username != "bob" {
		t.Fatalf("gitea fallback: %+v, %v", id, err)
	}

	// GitHub
	id, err = VerifyWithClient(ctx, srv.Client(), PlatformGitHub, srv.URL, "gh-tok")
	if err != nil || id != (Identity{Platform: PlatformGitHub, BaseURL: srv.URL, UserID: "7", Username: "octocat", DisplayName: "The Octocat"}) {
		t.Fatalf("github verify: %+v, %v", id, err)
	}

	// GitLab
	id, err = VerifyWithClient(ctx, srv.Client(), PlatformGitLab, srv.URL, "gl-tok")
	if err != nil || id != (Identity{Platform: PlatformGitLab, BaseURL: srv.URL, UserID: "101", Username: "gluser", DisplayName: "GitLab User"}) {
		t.Fatalf("gitlab verify: %+v, %v", id, err)
	}

	// Package-level Verify and nil client fallback (using defaultHTTPClient pointed at httptest server)
	oldClient := defaultHTTPClient
	defaultHTTPClient = srv.Client()
	t.Cleanup(func() { defaultHTTPClient = oldClient })

	id, err = Verify(ctx, PlatformGitHub, srv.URL, "gh-tok")
	if err != nil || id.Username != "octocat" {
		t.Fatalf("package Verify: %+v, %v", id, err)
	}
	id, err = VerifyWithClient(ctx, nil, PlatformGitHub, srv.URL, "gh-tok")
	if err != nil || id.Username != "octocat" {
		t.Fatalf("VerifyWithClient(nil): %+v, %v", id, err)
	}

	// Error cases
	if _, err := VerifyWithClient(ctx, srv.Client(), "invalid", srv.URL, "tok"); !errors.Is(err, ErrInvalidPlatform) {
		t.Fatalf("invalid platform: %v", err)
	}
	if _, err := VerifyWithClient(ctx, srv.Client(), PlatformGitHub, srv.URL, "   "); err == nil {
		t.Fatal("empty token succeeded")
	}
	if _, err := VerifyWithClient(ctx, srv.Client(), PlatformGitea, srv.URL, "wrong"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 should wrap ErrUnauthorized: %v", err)
	}
	if _, err := VerifyWithClient(ctx, srv.Client(), PlatformGitea, srv.URL+"/gitea-fallback", "wrong"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("403 should wrap ErrUnauthorized: %v", err)
	}
	if _, err := VerifyWithClient(ctx, srv.Client(), PlatformGitHub, srv.URL+"/bad-status", "gh-tok"); err == nil {
		t.Fatal("500 succeeded")
	}
	if _, err := VerifyWithClient(ctx, srv.Client(), PlatformGitHub, srv.URL+"/bad-json", "gh-tok"); err == nil {
		t.Fatal("bad json succeeded")
	}
	if _, err := VerifyWithClient(ctx, srv.Client(), PlatformGitHub, srv.URL+"/bad-id", "gh-tok"); err == nil {
		t.Fatal("bad id succeeded")
	}
	if _, err := VerifyWithClient(ctx, srv.Client(), PlatformGitHub, srv.URL+"/incomplete", "gh-tok"); err == nil {
		t.Fatal("incomplete identity succeeded")
	}

	// Transport error and body read error
	failClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
	if _, err := VerifyWithClient(ctx, failClient, PlatformGitHub, srv.URL, "gh-tok"); err == nil {
		t.Fatal("transport failure succeeded")
	}
	readFailClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(errReader{})}, nil
	})}
	if _, err := VerifyWithClient(ctx, readFailClient, PlatformGitHub, srv.URL, "gh-tok"); err == nil {
		t.Fatal("body read failure succeeded")
	}
}

func TestStoreCRUDAndSecretScrubbing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user":
			_, _ = w.Write([]byte(`{"id":1,"login":"gitea-bot","full_name":"Gitea Bot"}`))
		case "/user":
			_, _ = w.Write([]byte(`{"id":2,"login":"gh-bot","name":"GitHub Bot"}`))
		case "/api/v4/user":
			_, _ = w.Write([]byte(`{"id":3,"username":"gl-bot","name":"GitLab Bot"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	creds := credentials.Open(dir)

	// Seed an LLM access to ensure complete isolation between LLM and forge accounts.
	llmAccess, err := creds.Put(credentials.Access{
		Provider: "openai",
		Name:     "OpenAI Prod",
		Credentials: credentials.Credentials{
			Title:  "OpenAI",
			Secret: json.RawMessage(`{"api_key":"sk-secret"}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	store := NewStoreWithClient(creds, srv.Client())
	ctx := context.Background()

	// Add Gitea, GitHub, GitLab accounts
	gtAcc, err := store.Add(ctx, AddInput{
		Name:     "  Work Gitea ",
		Platform: PlatformGitea,
		BaseURL:  srv.URL + "/",
		Token:    "tok-gitea-secret",
	})
	if err != nil {
		t.Fatalf("Add gitea: %v", err)
	}
	if gtAcc.Name != "Work Gitea" || gtAcc.Platform != PlatformGitea || gtAcc.BaseURL != srv.URL || gtAcc.Username != "gitea-bot" || gtAcc.UserID != "1" || gtAcc.DisplayName != "Gitea Bot" {
		t.Fatalf("unexpected gitea account: %+v", gtAcc)
	}

	// Default name falls back to username
	ghAcc, err := store.Add(ctx, AddInput{
		Platform: PlatformGitHub,
		BaseURL:  srv.URL,
		Token:    "tok-github-secret",
	})
	if err != nil || ghAcc.Name != "gh-bot" {
		t.Fatalf("Add github: %+v, %v", ghAcc, err)
	}

	glAcc, err := store.Add(ctx, AddInput{
		Name:     "GitLab CI",
		Platform: PlatformGitLab,
		BaseURL:  srv.URL,
		Token:    "tok-gitlab-secret",
	})
	if err != nil || glAcc.Platform != PlatformGitLab {
		t.Fatalf("Add gitlab: %+v, %v", glAcc, err)
	}

	// Verify credentials.Access provider namespace and Secrets() automatic scrubbing
	rawAccess, err := creds.Get(gtAcc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rawAccess.Provider != "forge:gitea" || rawAccess.Title != "Gitea" {
		t.Fatalf("unexpected raw access metadata: %+v", rawAccess)
	}
	if secrets := rawAccess.Secrets(); !slices.Equal(secrets, []string{"tok-gitea-secret"}) {
		t.Fatalf("Secrets() = %v, want [tok-gitea-secret]", secrets)
	}

	// List returns only the 3 forge accounts, never the OpenAI access
	list, err := store.List()
	if err != nil || len(list) != 3 {
		t.Fatalf("List() = %+v, %v", list, err)
	}

	// Get and Token on forge account vs LLM account vs missing ID
	got, err := store.Get(gtAcc.ID)
	if err != nil || got != gtAcc {
		t.Fatalf("Get(%s) = %+v, %v", gtAcc.ID, got, err)
	}
	tok, err := store.Token(gtAcc.ID)
	if err != nil || tok != "tok-gitea-secret" {
		t.Fatalf("Token(%s) = (%q, %v)", gtAcc.ID, tok, err)
	}
	if _, err := store.Get(llmAccess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(llm) = %v, want ErrNotFound", err)
	}
	if _, err := store.Token(llmAccess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Token(llm) = %v, want ErrNotFound", err)
	}
	if _, err := store.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) = %v, want ErrNotFound", err)
	}
	if _, err := store.Token("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Token(missing) = %v, want ErrNotFound", err)
	}

	// Rename
	if _, err := store.Rename(gtAcc.ID, "   "); err == nil {
		t.Fatal("Rename with blank name succeeded")
	}
	if _, err := store.Rename(llmAccess.ID, "Hijack"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Rename(llm) = %v, want ErrNotFound", err)
	}
	renamed, err := store.Rename(gtAcc.ID, "  Renamed Gitea ")
	if err != nil || renamed.Name != "Renamed Gitea" {
		t.Fatalf("Rename = %+v, %v", renamed, err)
	}
	if got, err := store.Get(gtAcc.ID); err != nil || got.Name != "Renamed Gitea" {
		t.Fatalf("Get after rename = %+v, %v", got, err)
	}

	// Remove
	if err := store.Remove(llmAccess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Remove(llm) = %v, want ErrNotFound", err)
	}
	if err := store.Remove(glAcc.ID); err != nil {
		t.Fatalf("Remove(gitlab): %v", err)
	}
	if _, err := store.Get(glAcc.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get removed = %v, want ErrNotFound", err)
	}
	// LLM access must remain untouched
	if _, err := creds.Get(llmAccess.ID); err != nil {
		t.Fatalf("LLM access was affected: %v", err)
	}

	// NewStore (default client) constructor check
	defaultStore := NewStore(creds)
	if defaultStore.httpClient() != defaultHTTPClient {
		t.Fatal("NewStore did not fall back to defaultHTTPClient")
	}
	if list, err := defaultStore.List(); err != nil || len(list) != 2 {
		t.Fatalf("NewStore.List() = %+v, %v", list, err)
	}
}

func TestAuthorize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user":
			_, _ = w.Write([]byte(`{"id":1,"login":"gitea-dev"}`))
		case "/user":
			_, _ = w.Write([]byte(`{"id":2,"login":"gh-dev"}`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	creds := credentials.Open(dir)
	store := NewStoreWithClient(creds, srv.Client())
	ctx := context.Background()

	gtAcc, err := store.Add(ctx, AddInput{Platform: PlatformGitea, BaseURL: srv.URL, Token: "gt-tok"})
	if err != nil {
		t.Fatal(err)
	}
	ghAcc, err := store.Add(ctx, AddInput{Platform: PlatformGitHub, BaseURL: srv.URL, Token: "gh-tok"})
	if err != nil {
		t.Fatal(err)
	}

	// Authorized: matches platform + normalized baseURL (ignoring trailing slash & case)
	acc, tok, err := store.Authorize([]string{" ", "missing-id", ghAcc.ID, gtAcc.ID}, PlatformGitea, strings.ToUpper(srv.URL)+"/")
	if err != nil || acc.ID != gtAcc.ID || tok != "gt-tok" {
		t.Fatalf("Authorize matched: (%+v, %q, %v)", acc, tok, err)
	}

	// Fail closed: no assigned accounts
	if _, _, err := store.Authorize(nil, PlatformGitea, srv.URL); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("no accounts: %v", err)
	}
	// Fail closed: agent only has GitHub, requests Gitea
	if _, _, err := store.Authorize([]string{ghAcc.ID}, PlatformGitea, srv.URL); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong platform: %v", err)
	}
	// Fail closed: different BaseURL
	if _, _, err := store.Authorize([]string{gtAcc.ID}, PlatformGitea, "https://other.gitea.example"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong baseURL: %v", err)
	}
	// Fail closed: invalid platform/baseURL
	if _, _, err := store.Authorize([]string{gtAcc.ID}, "invalid", srv.URL); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("invalid platform: %v", err)
	}
	// Fail closed: nil store
	var nilStore *Store
	if _, _, err := nilStore.Authorize([]string{gtAcc.ID}, PlatformGitea, srv.URL); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil store: %v", err)
	}
}

func TestStoreErrorsAndCorruptEntries(t *testing.T) {
	ctx := context.Background()

	// Nil store checks
	var nilStore *Store
	if _, err := nilStore.Add(ctx, AddInput{}); err == nil {
		t.Fatal("nilStore.Add succeeded")
	}
	if _, err := nilStore.List(); err == nil {
		t.Fatal("nilStore.List succeeded")
	}
	if _, err := nilStore.Get("x"); err == nil {
		t.Fatal("nilStore.Get succeeded")
	}
	if _, err := nilStore.Token("x"); err == nil {
		t.Fatal("nilStore.Token succeeded")
	}
	if _, err := nilStore.Rename("x", "y"); err == nil {
		t.Fatal("nilStore.Rename succeeded")
	}
	if err := nilStore.Remove("x"); err == nil {
		t.Fatal("nilStore.Remove succeeded")
	}

	// Add verification failure
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	dir := t.TempDir()
	creds := credentials.Open(dir)
	store := NewStoreWithClient(creds, srv.Client())
	if _, err := store.Add(ctx, AddInput{Platform: PlatformGitHub, BaseURL: srv.URL, Token: "bad"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Add unauthorized: %v", err)
	}

	// Corrupt account data & corrupt/empty secret in credentials.json
	credPath := filepath.Join(dir, credentials.FileName)
	corruptData := `{"accesses":[{"id":"bad-data","provider":"forge:gitea","data":"not-an-object","secret":{"token":"x"}}]}`
	if err := os.WriteFile(credPath, []byte(corruptData), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(); err == nil {
		t.Fatal("List on corrupt data succeeded")
	}
	if _, err := store.Get("bad-data"); err == nil {
		t.Fatal("Get on corrupt data succeeded")
	}
	if _, _, err := store.Authorize([]string{"bad-data"}, PlatformGitea, "https://gitea.example.com"); err == nil || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Authorize on corrupt data: %v", err)
	}

	corruptSecret := `{"accesses":[
		{"id":"bad-sec","provider":"forge:gitea","data":{"base_url":"https://gitea.example.com","username":"u","user_id":"1"},"secret":"not-an-object"},
		{"id":"empty-sec","provider":"forge:gitea","data":{"base_url":"https://gitea.example.com","username":"u","user_id":"1"},"secret":{"token":"  "}}
	]}`
	if err := os.WriteFile(credPath, []byte(corruptSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Token("bad-sec"); err == nil {
		t.Fatal("Token on corrupt secret succeeded")
	}
	if _, err := store.Token("empty-sec"); err == nil {
		t.Fatal("Token on empty secret succeeded")
	}
	if _, _, err := store.Authorize([]string{"empty-sec"}, PlatformGitea, "https://gitea.example.com"); err == nil || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Authorize on empty secret: %v", err)
	}

	// Unreadable / broken JSON credentials.json
	if err := os.WriteFile(credPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(); err == nil {
		t.Fatal("List on broken JSON succeeded")
	}
	if _, err := store.Get("x"); err == nil {
		t.Fatal("Get on broken JSON succeeded")
	}
	if _, err := store.Token("x"); err == nil {
		t.Fatal("Token on broken JSON succeeded")
	}

	// Store write failures (Add Put failure and Rename failure when lock path is blocked)
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":1,"login":"ok"}`))
	}))
	defer okSrv.Close()

	roDir := t.TempDir()
	roCreds := credentials.Open(roDir)
	roStore := NewStoreWithClient(roCreds, okSrv.Client())
	acc, err := roStore.Add(ctx, AddInput{Platform: PlatformGitHub, BaseURL: okSrv.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	// Block the lock file by creating a directory at LockName
	lockPath := filepath.Join(roDir, credentials.LockName)
	_ = os.Remove(lockPath)
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := roStore.Add(ctx, AddInput{Platform: PlatformGitHub, BaseURL: okSrv.URL, Token: "tok"}); err == nil {
		t.Fatal("Add succeeded with blocked lock")
	}
	if _, err := roStore.Rename(acc.ID, "New Name"); err == nil {
		t.Fatal("Rename succeeded with blocked lock")
	}
}

func TestLocalHandle(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Pythia", "@pythia"},
		{"  Code Reviewer  ", "@code-reviewer"},
		{"@already_slugged!", "@already-slugged"},
		{"foo---bar", "@foo-bar"},
		{"123 Test 456", "@123-test-456"},
		{"", "@agent"},
		{"!!!", "@agent"},
		{"---", "@agent"},
	}
	for _, tc := range tests {
		if got := LocalHandle(tc.in); got != tc.want {
			t.Fatalf("LocalHandle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
