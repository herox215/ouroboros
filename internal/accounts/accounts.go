// Package accounts manages forge platform accounts (Gitea, GitHub, GitLab)
// stored in the node's credentials.Store, along with live identity
// verification, static per-agent authorization, and local handle formatting.
package accounts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ouroboros/internal/credentials"
)

// Supported forge platforms.
const (
	PlatformGitea  = "gitea"
	PlatformGitHub = "github"
	PlatformGitLab = "gitlab"
)

// ProviderPrefix namespaces forge accounts inside credentials.Access.Provider
// so they never collide with LLM provider accesses.
const ProviderPrefix = "forge:"

// Default base URLs for hosted platforms.
const (
	DefaultGitHubBaseURL = "https://api.github.com"
	DefaultGitLabBaseURL = "https://gitlab.com"
)

// Sentinel errors returned by this package.
var (
	// ErrUnauthorized is returned when an agent is not authorized for a
	// platform/baseURL or when remote token verification is rejected.
	ErrUnauthorized = errors.New("account unauthorized")
	// ErrNotFound is returned when an account ID does not exist in the store.
	ErrNotFound = errors.New("account not found")
	// ErrInvalidPlatform is returned for unsupported forge platforms.
	ErrInvalidPlatform = errors.New("unsupported platform")
)

// Account is a verified forge platform account (non-secret metadata only).
type Account struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Platform    string `json:"platform"`
	BaseURL     string `json:"base_url"`
	Username    string `json:"username"`
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name,omitempty"`
}

// Identity is the verified remote identity returned by Verify.
type Identity struct {
	Platform    string `json:"platform"`
	BaseURL     string `json:"base_url"`
	UserID      string `json:"user_id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name,omitempty"`
}

// AddInput holds the parameters to verify and store a new platform account.
type AddInput struct {
	Name     string
	Platform string
	BaseURL  string
	Token    string
}

type accountData struct {
	BaseURL     string `json:"base_url"`
	Username    string `json:"username"`
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name,omitempty"`
}

type accountSecret struct {
	Token string `json:"token"`
}

// Store manages forge platform accounts backed by a credentials.Store.
type Store struct {
	creds  *credentials.Store
	client *http.Client
}

// NewStore returns an account store backed by creds using a default HTTP client.
func NewStore(creds *credentials.Store) *Store {
	return NewStoreWithClient(creds, nil)
}

// NewStoreWithClient returns an account store backed by creds and an injectable
// HTTP client (useful for httptest-based verification tests).
func NewStoreWithClient(creds *credentials.Store, client *http.Client) *Store {
	return &Store{creds: creds, client: client}
}

func (s *Store) httpClient() *http.Client {
	if s != nil && s.client != nil {
		return s.client
	}
	return defaultHTTPClient
}

var defaultHTTPClient = &http.Client{Timeout: 15 * time.Second}

// ValidPlatform reports whether platform is one of the supported forge platforms.
func ValidPlatform(platform string) bool {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case PlatformGitea, PlatformGitHub, PlatformGitLab:
		return true
	default:
		return false
	}
}

func providerFor(platform string) string {
	return ProviderPrefix + platform
}

func platformFromProvider(provider string) (string, bool) {
	p, ok := strings.CutPrefix(provider, ProviderPrefix)
	if !ok || !ValidPlatform(p) {
		return "", false
	}
	return p, true
}

func platformTitle(platform string) string {
	switch platform {
	case PlatformGitea:
		return "Gitea"
	case PlatformGitHub:
		return "GitHub"
	default:
		return "GitLab"
	}
}

// NormalizeBaseURL validates platform and normalizes baseURL without a trailing
// slash. GitHub defaults to https://api.github.com and GitLab defaults to
// https://gitlab.com; Gitea requires an explicit baseURL.
func NormalizeBaseURL(platform, raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(platform))
	if !ValidPlatform(p) {
		return "", fmt.Errorf("%w: %q", ErrInvalidPlatform, platform)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		switch p {
		case PlatformGitHub:
			return DefaultGitHubBaseURL, nil
		case PlatformGitLab:
			return DefaultGitLabBaseURL, nil
		default:
			return "", errors.New("gitea base_url is required")
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid base_url %q: must use http or https with a host", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid base_url %q: must not include query or fragment", raw)
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

// Verify checks token against the platform's /user endpoint using the default
// HTTP client and returns the resolved remote identity.
func Verify(ctx context.Context, platform, baseURL, token string) (Identity, error) {
	return VerifyWithClient(ctx, defaultHTTPClient, platform, baseURL, token)
}

// Verify checks token against the platform's /user endpoint using the store's
// configured HTTP client.
func (s *Store) Verify(ctx context.Context, platform, baseURL, token string) (Identity, error) {
	return VerifyWithClient(ctx, s.httpClient(), platform, baseURL, token)
}

// VerifyWithClient checks token against the platform's /user endpoint using
// client (falling back to the default HTTP client if client is nil).
func VerifyWithClient(ctx context.Context, client *http.Client, platform, baseURL, token string) (Identity, error) {
	p := strings.ToLower(strings.TrimSpace(platform))
	normBase, err := NormalizeBaseURL(p, baseURL)
	if err != nil {
		return Identity{}, err
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return Identity{}, errors.New("token is required")
	}
	if client == nil {
		client = defaultHTTPClient
	}

	var endpoint string
	switch p {
	case PlatformGitea:
		endpoint = normBase + "/api/v1/user"
	case PlatformGitHub:
		endpoint = normBase + "/user"
	default:
		endpoint = normBase + "/api/v4/user"
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil) // normBase already validated by url.Parse
	switch p {
	case PlatformGitea:
		req.Header.Set("Authorization", "token "+tok)
	case PlatformGitHub:
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "ouroboros")
	default:
		req.Header.Set("PRIVATE-TOKEN", tok)
	}

	resp, err := client.Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("verify %s account: %w", p, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return Identity{}, fmt.Errorf("%w: %s returned HTTP %d", ErrUnauthorized, p, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return Identity{}, fmt.Errorf("verify %s account: unexpected HTTP %d", p, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Identity{}, fmt.Errorf("read %s user response: %w", p, err)
	}

	var raw struct {
		ID       flexID `json:"id"`
		Login    string `json:"login"`
		Username string `json:"username"`
		FullName string `json:"full_name"`
		Name     string `json:"name"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Identity{}, fmt.Errorf("decode %s user response: %w", p, err)
	}

	var username, displayName string
	switch p {
	case PlatformGitea:
		username = cmp.Or(strings.TrimSpace(raw.Login), strings.TrimSpace(raw.Username))
		displayName = strings.TrimSpace(raw.FullName)
	case PlatformGitHub:
		username = strings.TrimSpace(raw.Login)
		displayName = strings.TrimSpace(raw.Name)
	default:
		username = strings.TrimSpace(raw.Username)
		displayName = strings.TrimSpace(raw.Name)
	}
	username = strings.TrimPrefix(username, "@")
	userID := strings.TrimSpace(string(raw.ID))
	if userID == "" || username == "" {
		return Identity{}, fmt.Errorf("verify %s account: incomplete user identity", p)
	}

	return Identity{
		Platform:    p,
		BaseURL:     normBase,
		UserID:      userID,
		Username:    username,
		DisplayName: displayName,
	}, nil
}

// flexID unmarshals a JSON integer or string user ID into a string.
type flexID string

func (f *flexID) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*f = flexID(s)
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err == nil {
		*f = flexID(strconv.FormatInt(n, 10))
		return nil
	}
	return fmt.Errorf("invalid user id %s", string(b))
}

func (s *Store) checkStore() error {
	if s == nil || s.creds == nil {
		return errors.New("accounts: credential store is not configured")
	}
	return nil
}

// Add verifies the token live against the platform's /user endpoint and saves
// the account into the underlying credentials.Store.
func (s *Store) Add(ctx context.Context, in AddInput) (Account, error) {
	if err := s.checkStore(); err != nil {
		return Account{}, err
	}
	id, err := s.Verify(ctx, in.Platform, in.BaseURL, in.Token)
	if err != nil {
		return Account{}, err
	}

	name := cmp.Or(strings.TrimSpace(in.Name), id.Username)
	dataBytes, _ := json.Marshal(accountData{
		BaseURL:     id.BaseURL,
		Username:    id.Username,
		UserID:      id.UserID,
		DisplayName: id.DisplayName,
	})
	secretBytes, _ := json.Marshal(accountSecret{
		Token: strings.TrimSpace(in.Token),
	})

	saved, err := s.creds.Put(credentials.Access{
		Provider: providerFor(id.Platform),
		Name:     name,
		Credentials: credentials.Credentials{
			Title:  platformTitle(id.Platform),
			About:  fmt.Sprintf("@%s (%s)", id.Username, id.BaseURL),
			Data:   dataBytes,
			Secret: secretBytes,
		},
	})
	if err != nil {
		return Account{}, err
	}
	return Account{
		ID:          saved.ID,
		Name:        saved.Name,
		Platform:    id.Platform,
		BaseURL:     id.BaseURL,
		Username:    id.Username,
		UserID:      id.UserID,
		DisplayName: id.DisplayName,
	}, nil
}

func accountFromAccess(a credentials.Access) (Account, bool, error) {
	platform, ok := platformFromProvider(a.Provider)
	if !ok {
		return Account{}, false, nil
	}
	var data accountData
	if err := json.Unmarshal(a.Data, &data); err != nil {
		return Account{}, true, fmt.Errorf("corrupt account data for %s: %w", a.ID, err)
	}
	return Account{
		ID:          a.ID,
		Name:        cmp.Or(a.Name, data.Username),
		Platform:    platform,
		BaseURL:     data.BaseURL,
		Username:    strings.TrimPrefix(data.Username, "@"),
		UserID:      data.UserID,
		DisplayName: data.DisplayName,
	}, true, nil
}

// List returns all forge platform accounts stored in credentials.Store,
// ignoring non-forge (e.g. LLM) accesses.
func (s *Store) List() ([]Account, error) {
	if err := s.checkStore(); err != nil {
		return nil, err
	}
	accesses, err := s.creds.List()
	if err != nil {
		return nil, err
	}
	var out []Account
	for _, a := range accesses {
		acc, ok, err := accountFromAccess(a)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, acc)
		}
	}
	return out, nil
}

// Get returns the forge account with the given ID, or ErrNotFound.
func (s *Store) Get(id string) (Account, error) {
	if err := s.checkStore(); err != nil {
		return Account{}, err
	}
	a, err := s.creds.Get(id)
	if errors.Is(err, credentials.ErrGone) {
		return Account{}, ErrNotFound
	}
	if err != nil {
		return Account{}, err
	}
	acc, ok, err := accountFromAccess(a)
	if err != nil {
		return Account{}, err
	}
	if !ok {
		return Account{}, ErrNotFound
	}
	return acc, nil
}

// Token returns the secret token for the forge account id, or ErrNotFound.
func (s *Store) Token(id string) (string, error) {
	if err := s.checkStore(); err != nil {
		return "", err
	}
	a, err := s.creds.Get(id)
	if errors.Is(err, credentials.ErrGone) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if _, ok := platformFromProvider(a.Provider); !ok {
		return "", ErrNotFound
	}
	var sec accountSecret
	if err := json.Unmarshal(a.Secret, &sec); err != nil {
		return "", fmt.Errorf("corrupt account secret for %s: %w", id, err)
	}
	tok := strings.TrimSpace(sec.Token)
	if tok == "" {
		return "", fmt.Errorf("empty token for account %s", id)
	}
	return tok, nil
}

// Rename updates the display name of the forge account id.
func (s *Store) Rename(id, name string) (Account, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return Account{}, errors.New("account name cannot be empty")
	}
	acc, err := s.Get(id)
	if err != nil {
		return Account{}, err
	}
	if err := s.creds.Rename(id, trimmed); err != nil {
		return Account{}, err
	}
	acc.Name = trimmed
	return acc, nil
}

// Remove deletes the forge account id from credentials.Store.
func (s *Store) Remove(id string) error {
	if _, err := s.Get(id); err != nil {
		return err
	}
	return s.creds.Remove(id)
}

// Authorize statically enforces that an agent holds an assigned account
// matching platform and normalized baseURL. It fails closed with
// ErrUnauthorized if no assigned account matches.
func (s *Store) Authorize(agentAccounts []string, platform, baseURL string) (Account, string, error) {
	if err := s.checkStore(); err != nil {
		return Account{}, "", fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	normBase, err := NormalizeBaseURL(platform, baseURL)
	if err != nil {
		return Account{}, "", fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	p := strings.ToLower(strings.TrimSpace(platform))
	for _, rawID := range agentAccounts {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		acc, err := s.Get(id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return Account{}, "", err
		}
		if acc.Platform != p || acc.BaseURL != normBase {
			continue
		}
		tok, err := s.Token(acc.ID)
		if err != nil {
			return Account{}, "", err
		}
		return acc, tok, nil
	}
	return Account{}, "", fmt.Errorf("%w: no assigned %s account for %s", ErrUnauthorized, p, normBase)
}

// LocalHandle normalizes an agent or profile name into a lowercase @handle
// slug containing only a-z, 0-9, and hyphens, for local and markdown boards.
func LocalHandle(name string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "agent"
	}
	return "@" + slug
}
