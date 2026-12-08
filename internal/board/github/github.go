// Package github implements board.Backend and board.ReviewBackend for GitHub
// repositories, supporting GitHub Projects v2 (GraphQL) and label-based lanes,
// incremental ETag/since sync, linked Pull Requests, and code reviews.
package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/board"
	"ouroboros/internal/board/forgeutil"
)

// TokenResolver resolves an account ID to its API token.
type TokenResolver = forgeutil.TokenResolver

// Compile-time interface assertions.
var (
	_ board.Backend       = (*Adapter)(nil)
	_ board.ReviewBackend = (*Adapter)(nil)
)

// Adapter is a GitHub remote board backend.
type Adapter struct {
	cfg     board.BoardConfig
	baseURL string
	owner   string
	repo    string
	tokens  TokenResolver
	client  *http.Client

	mu    sync.Mutex
	cache map[string]board.Item
}

// Register registers the GitHub board provider in reg for board.SourceGitHub.
func Register(reg *board.Registry, tokens TokenResolver, client *http.Client) error {
	return reg.Register(board.SourceGitHub, func(cfg board.BoardConfig) (board.Backend, error) {
		return New(cfg, tokens, client)
	})
}

// New constructs a GitHub board adapter for cfg.
func New(cfg board.BoardConfig, tokens TokenResolver, client *http.Client) (*Adapter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	baseURL, err := accounts.NormalizeBaseURL(accounts.PlatformGitHub, cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", board.ErrInvalidConfig, err)
	}
	owner, repo, err := forgeutil.SplitRepo(cfg.Repo)
	if err != nil {
		return nil, err
	}
	return &Adapter{
		cfg:     cfg.Clone(),
		baseURL: baseURL,
		owner:   owner,
		repo:    repo,
		tokens:  tokens,
		client:  client,
		cache:   make(map[string]board.Item),
	}, nil
}

func authFor(token string) forgeutil.AuthFunc {
	return func(req *http.Request) {
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "ouroboros")
	}
}

func (a *Adapter) repoAPI(suffix string) string {
	return fmt.Sprintf("%s/repos/%s/%s%s", a.baseURL, url.PathEscape(a.owner), url.PathEscape(a.repo), suffix)
}

// --- Wire types ---

type ghUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

func (u *ghUser) name() string {
	if u == nil {
		return ""
	}
	return u.Login
}

func (u *ghUser) idString() string {
	if u == nil || u.ID == 0 {
		return ""
	}
	return strconv.FormatInt(u.ID, 10)
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	User        *ghUser   `json:"user"`
	Labels      []ghLabel `json:"labels"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
}

type ghComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	User      *ghUser   `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ghPRBranch struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type ghPull struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	MergedAt  *time.Time `json:"merged_at"`
	HTMLURL   string     `json:"html_url"`
	Head      ghPRBranch `json:"head"`
	Base      ghPRBranch `json:"base"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type ghStatus struct {
	State string `json:"state"`
}

type ghFileDiff struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	Patch            string `json:"patch"`
}

type ghReviewComment struct {
	ID           int64     `json:"id"`
	Body         string    `json:"body"`
	Path         string    `json:"path"`
	Line         int       `json:"line"`
	OriginalLine int       `json:"original_line"`
	Side         string    `json:"side"`
	HTMLURL      string    `json:"html_url"`
	User         *ghUser   `json:"user"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// --- Projects v2 GraphQL types ---

type gqlProjectResponse struct {
	Data struct {
		Node *gqlProjectV2 `json:"node"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type gqlProjectV2 struct {
	ID    string `json:"id"`
	Field *struct {
		ID      string `json:"id"`
		Options []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"options"`
	} `json:"field"`
	Items struct {
		Nodes []struct {
			ID      string `json:"id"`
			Content *struct {
				Number int `json:"number"`
			} `json:"content"`
			FieldValueByName *struct {
				OptionID string `json:"optionId"`
			} `json:"fieldValueByName"`
		} `json:"nodes"`
	} `json:"items"`
}

type projectInfo struct {
	ProjectID  string
	FieldID    string
	Lanes      []board.Lane
	LaneByNum  map[int]string
	ItemNodeID map[int]string
}

const projectV2Query = `query($id: ID!) {
  node(id: $id) {
    ... on ProjectV2 {
      id
      field(name: "Status") {
        ... on ProjectV2SingleSelectField {
          id
          options { id name }
        }
      }
      items(first: 100) {
        nodes {
          id
          content { ... on Issue { number } }
          fieldValueByName(name: "Status") {
            ... on ProjectV2ItemFieldSingleSelectValue { optionId }
          }
        }
      }
    }
  }
}`

const updateProjectItemMutation = `mutation($projectId: ID!, $itemId: ID!, $fieldId: ID!, $optionId: String!) {
  updateProjectV2ItemFieldValue(input: {
    projectId: $projectId
    itemId: $itemId
    fieldId: $fieldId
    value: { singleSelectOptionId: $optionId }
  }) {
    projectV2Item { id }
  }
}`

// --- Sync ---

// Sync performs incremental synchronization against GitHub using ETag and since.
func (a *Adapter) Sync(ctx context.Context, cursor board.SyncCursor) (board.SyncResult, error) {
	token, err := forgeutil.ResolveReadToken(a.tokens, a.cfg.ReadAccount)
	if err != nil {
		return board.SyncResult{}, err
	}
	auth := authFor(token)

	a.mu.Lock()
	hasCache := len(a.cache) > 0
	a.mu.Unlock()

	q := url.Values{}
	q.Set("state", "all")
	q.Set("per_page", "100")
	if !cursor.Since.IsZero() && hasCache {
		q.Set("since", cursor.Since.UTC().Format(time.RFC3339))
	}

	issues, etag, notMod, err := a.listIssues(ctx, auth, a.repoAPI("/issues?")+q.Encode(), cursor.ETag)
	if err != nil {
		return board.SyncResult{}, err
	}
	if notMod {
		return board.SyncResult{Cursor: cursor.Clone(), Changed: false}, nil
	}

	lanes, laneByIssue, err := a.resolveLanes(ctx, auth)
	if err != nil {
		return board.SyncResult{}, err
	}

	linkedPRs, err := a.fetchLinkedPRs(ctx, auth)
	if err != nil {
		return board.SyncResult{}, err
	}

	updated := make([]board.Item, 0, len(issues))
	for _, iss := range issues {
		if iss.PullRequest != nil {
			continue
		}
		comments, err := a.fetchComments(ctx, auth, iss.Number)
		if err != nil {
			return board.SyncResult{}, err
		}
		updated = append(updated, a.toItem(iss, laneByIssue, comments, linkedPRs[iss.Number]))
	}

	a.mu.Lock()
	merged := forgeutil.MergeCachedItems(a.cache, updated)
	a.mu.Unlock()

	events, nextCursor := forgeutil.DiffEvents(a.cfg.ID, cursor, merged, etag)
	return board.SyncResult{
		Lanes:   lanes,
		Items:   merged,
		Events:  events,
		Cursor:  nextCursor,
		Changed: true,
	}, nil
}

func (a *Adapter) listIssues(ctx context.Context, auth forgeutil.AuthFunc, firstURL, etag string) ([]ghIssue, string, bool, error) {
	var all []ghIssue
	nextURL := firstURL
	var respETag string
	first := true
	for nextURL != "" {
		var page []ghIssue
		opt := forgeutil.RequestOptions{Method: http.MethodGet, URL: nextURL, Auth: auth}
		if first {
			opt.ETag = etag
		}
		res, err := forgeutil.DoJSON(ctx, a.client, "github", opt, &page)
		if err != nil {
			return nil, "", false, err
		}
		if res.NotModified {
			return nil, res.ETag, true, nil
		}
		if first {
			respETag = res.ETag
			first = false
		}
		all = append(all, page...)
		nextURL = forgeutil.NextLink(res.Header.Get("Link"))
	}
	return all, respETag, false, nil
}

func (a *Adapter) resolveLanes(ctx context.Context, auth forgeutil.AuthFunc) ([]board.Lane, map[int]string, error) {
	if strings.TrimSpace(a.cfg.Project) == "" {
		return forgeutil.LabelLanes(a.cfg.LaneLabels, "open", "closed"), nil, nil
	}
	info, err := a.fetchProjectV2(ctx, auth)
	if err != nil {
		return nil, nil, err
	}
	return info.Lanes, info.LaneByNum, nil
}

func (a *Adapter) fetchProjectV2(ctx context.Context, auth forgeutil.AuthFunc) (projectInfo, error) {
	var resp gqlProjectResponse
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.baseURL + "/graphql",
		Body: map[string]any{
			"query":     projectV2Query,
			"variables": map[string]any{"id": strings.TrimSpace(a.cfg.Project)},
		},
		Auth: auth,
	}, &resp); err != nil {
		return projectInfo{}, err
	}
	if len(resp.Errors) > 0 {
		return projectInfo{}, fmt.Errorf("github graphql error: %s", resp.Errors[0].Message)
	}
	if resp.Data.Node == nil || resp.Data.Node.Field == nil {
		return projectInfo{}, fmt.Errorf("github project %q not found or missing Status field", a.cfg.Project)
	}

	info := projectInfo{
		ProjectID:  resp.Data.Node.ID,
		FieldID:    resp.Data.Node.Field.ID,
		LaneByNum:  make(map[int]string),
		ItemNodeID: make(map[int]string),
	}
	for i, opt := range resp.Data.Node.Field.Options {
		lower := strings.ToLower(strings.TrimSpace(opt.Name))
		info.Lanes = append(info.Lanes, board.Lane{
			ID:       opt.ID,
			Name:     opt.Name,
			Terminal: lower == "done" || lower == "closed",
			Order:    i,
		})
	}
	for _, n := range resp.Data.Node.Items.Nodes {
		if n.Content == nil || n.Content.Number <= 0 {
			continue
		}
		info.ItemNodeID[n.Content.Number] = n.ID
		if n.FieldValueByName != nil && n.FieldValueByName.OptionID != "" {
			info.LaneByNum[n.Content.Number] = n.FieldValueByName.OptionID
		}
	}
	return info, nil
}

func (a *Adapter) fetchComments(ctx context.Context, auth forgeutil.AuthFunc, number int) ([]board.ItemComment, error) {
	var raw []ghComment
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/issues/%d/comments", number)),
		Auth:   auth,
	}, &raw); err != nil {
		return nil, err
	}
	out := make([]board.ItemComment, 0, len(raw))
	for _, c := range raw {
		out = append(out, toItemComment(c))
	}
	return out, nil
}

func toItemComment(c ghComment) board.ItemComment {
	return board.ItemComment{
		ID:       strconv.FormatInt(c.ID, 10),
		Author:   c.User.name(),
		AuthorID: c.User.idString(),
		Body:     c.Body,
		URL:      c.HTMLURL,
		Created:  c.CreatedAt,
		Updated:  c.UpdatedAt,
	}
}

func (a *Adapter) fetchLinkedPRs(ctx context.Context, auth forgeutil.AuthFunc) (map[int][]board.LinkedReview, error) {
	var pulls []ghPull
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI("/pulls?state=all&per_page=100"),
		Auth:   auth,
	}, &pulls); err != nil {
		return nil, err
	}
	linked := make(map[int][]board.LinkedReview)
	for _, pr := range pulls {
		refs := forgeutil.ReferencedIssueNumbers(pr.Title, pr.Body, pr.Head.Ref)
		if len(refs) == 0 {
			continue
		}
		checkState := a.fetchCommitCheckState(ctx, auth, pr.Head.SHA)
		lr := toLinkedReview(pr, checkState)
		for _, num := range refs {
			linked[num] = append(linked[num], lr)
		}
	}
	return linked, nil
}

func (a *Adapter) fetchCommitCheckState(ctx context.Context, auth forgeutil.AuthFunc, sha string) board.CheckState {
	if strings.TrimSpace(sha) == "" {
		return board.CheckUnknown
	}
	var st ghStatus
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI("/commits/" + url.PathEscape(sha) + "/status"),
		Auth:   auth,
	}, &st); err != nil {
		return board.CheckUnknown
	}
	return mapCheckState(st.State)
}

func mapCheckState(state string) board.CheckState {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "success":
		return board.CheckSuccess
	case "failure", "error":
		return board.CheckFailure
	case "pending":
		return board.CheckPending
	default:
		return board.CheckUnknown
	}
}

func toLinkedReview(pr ghPull, check board.CheckState) board.LinkedReview {
	state := board.ReviewOpen
	if pr.MergedAt != nil {
		state = board.ReviewMerged
	} else if strings.EqualFold(pr.State, "closed") {
		state = board.ReviewClosed
	}
	return board.LinkedReview{
		ID:         strconv.Itoa(pr.Number),
		Number:     pr.Number,
		Title:      pr.Title,
		State:      state,
		HeadBranch: pr.Head.Ref,
		BaseBranch: pr.Base.Ref,
		CheckState: check,
		URL:        pr.HTMLURL,
		Updated:    pr.UpdatedAt,
	}
}

func (a *Adapter) toItem(iss ghIssue, laneByIssue map[int]string, comments []board.ItemComment, reviews []board.LinkedReview) board.Item {
	labels := make([]string, 0, len(iss.Labels))
	for _, l := range iss.Labels {
		labels = append(labels, l.Name)
	}
	laneID := laneByIssue[iss.Number]
	if laneID == "" {
		laneID = forgeutil.ResolveLabelLane(iss.State, labels, a.cfg.LaneLabels, "open", "closed")
	}
	return board.Item{
		ID:       strconv.Itoa(iss.Number),
		Key:      fmt.Sprintf("#%d", iss.Number),
		BoardID:  a.cfg.ID,
		Title:    iss.Title,
		Body:     iss.Body,
		LaneID:   laneID,
		URL:      iss.HTMLURL,
		Author:   iss.User.name(),
		Labels:   labels,
		Created:  iss.CreatedAt,
		Updated:  iss.UpdatedAt,
		Comments: comments,
		Reviews:  reviews,
	}
}

// --- Write operations ---

// Create opens a new GitHub issue using actor.Token.
func (a *Adapter) Create(ctx context.Context, actor board.Actor, in board.CreateInput) (board.Item, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.Item{}, err
	}
	if strings.TrimSpace(in.Title) == "" {
		return board.Item{}, fmt.Errorf("%w: title is required", board.ErrInvalidConfig)
	}
	labels := forgeutil.MergeLabels(in.Labels, in.LaneID, a.cfg.LaneLabels)
	payload := map[string]any{
		"title": in.Title,
		"body":  in.Body,
	}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	var created ghIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.repoAPI("/issues"),
		Body:   payload,
		Auth:   authFor(tok),
	}, &created); err != nil {
		return board.Item{}, err
	}
	return a.toItem(created, nil, nil, nil), nil
}

// Edit updates title, body, and/or labels of a GitHub issue using actor.Token.
func (a *Adapter) Edit(ctx context.Context, actor board.Actor, itemID string, patch board.EditPatch) (board.Item, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.Item{}, err
	}
	num, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.Item{}, err
	}
	payload := map[string]any{}
	if patch.Title != nil {
		payload["title"] = *patch.Title
	}
	if patch.Body != nil {
		payload["body"] = *patch.Body
	}
	if patch.Labels != nil {
		payload["labels"] = *patch.Labels
	}
	var updated ghIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodPatch,
		URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
		Body:   payload,
		Auth:   authFor(tok),
	}, &updated); err != nil {
		return board.Item{}, err
	}
	return a.toItem(updated, nil, nil, nil), nil
}

// Move transitions a GitHub issue to laneID (updating Projects v2 Status or
// lane labels and closing/reopening for terminal lanes) using actor.Token.
func (a *Adapter) Move(ctx context.Context, actor board.Actor, itemID, laneID string) (board.Item, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.Item{}, err
	}
	num, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.Item{}, err
	}
	auth := authFor(tok)

	if strings.TrimSpace(a.cfg.Project) != "" {
		info, err := a.fetchProjectV2(ctx, auth)
		if err != nil {
			return board.Item{}, err
		}
		nodeID, ok := info.ItemNodeID[num]
		if !ok {
			return board.Item{}, fmt.Errorf("%w: issue #%d not in project %s", board.ErrItemNotFound, num, a.cfg.Project)
		}
		var mutResp gqlProjectResponse
		if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
			Method: http.MethodPost,
			URL:    a.baseURL + "/graphql",
			Body: map[string]any{
				"query": updateProjectItemMutation,
				"variables": map[string]any{
					"projectId": info.ProjectID,
					"itemId":    nodeID,
					"fieldId":   info.FieldID,
					"optionId":  laneID,
				},
			},
			Auth: auth,
		}, &mutResp); err != nil {
			return board.Item{}, err
		}
		if len(mutResp.Errors) > 0 {
			return board.Item{}, fmt.Errorf("github graphql error: %s", mutResp.Errors[0].Message)
		}
		wantState := "open"
		if forgeutil.IsTerminalLane(info.Lanes, laneID) {
			wantState = "closed"
		}
		var patched ghIssue
		if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
			Method: http.MethodPatch,
			URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
			Body:   map[string]any{"state": wantState},
			Auth:   auth,
		}, &patched); err != nil {
			return board.Item{}, err
		}
		return a.toItem(patched, map[int]string{num: laneID}, nil, nil), nil
	}

	var current ghIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
		Auth:   auth,
	}, &current); err != nil {
		return board.Item{}, err
	}
	existing := make([]string, 0, len(current.Labels))
	for _, l := range current.Labels {
		existing = append(existing, l.Name)
	}
	nextLabels := forgeutil.ApplyLaneLabel(existing, laneID, a.cfg.LaneLabels)
	lanes := forgeutil.LabelLanes(a.cfg.LaneLabels, "open", "closed")
	wantState := "open"
	if forgeutil.IsTerminalLane(lanes, laneID) {
		wantState = "closed"
	}
	var patched ghIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodPatch,
		URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
		Body: map[string]any{
			"labels": nextLabels,
			"state":  wantState,
		},
		Auth: auth,
	}, &patched); err != nil {
		return board.Item{}, err
	}
	return a.toItem(patched, nil, nil, nil), nil
}

// Comment posts a new comment on a GitHub issue using actor.Token.
func (a *Adapter) Comment(ctx context.Context, actor board.Actor, itemID, body string) (board.ItemComment, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.ItemComment{}, err
	}
	num, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.ItemComment{}, err
	}
	var created ghComment
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.repoAPI(fmt.Sprintf("/issues/%d/comments", num)),
		Body:   map[string]string{"body": body},
		Auth:   authFor(tok),
	}, &created); err != nil {
		return board.ItemComment{}, err
	}
	return toItemComment(created), nil
}

// --- ReviewBackend ---

// GetReviewDiff fetches the PR metadata and per-file patches from GitHub.
func (a *Adapter) GetReviewDiff(ctx context.Context, actor board.Actor, reviewID string) (board.ReviewDiff, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.ReviewDiff{}, err
	}
	num, err := forgeutil.ParsePositiveInt(reviewID)
	if err != nil {
		return board.ReviewDiff{}, err
	}
	auth := authFor(tok)

	var pr ghPull
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d", num)),
		Auth:   auth,
	}, &pr); err != nil {
		return board.ReviewDiff{}, err
	}

	var files []ghFileDiff
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d/files", num)),
		Auth:   auth,
	}, &files); err != nil {
		return board.ReviewDiff{}, err
	}

	var patchBuilder strings.Builder
	outFiles := make([]board.ReviewFileDiff, 0, len(files))
	for _, f := range files {
		outFiles = append(outFiles, board.ReviewFileDiff{
			Path:    f.Filename,
			OldPath: f.PreviousFilename,
			Status:  f.Status,
			Patch:   f.Patch,
		})
		if f.Patch != "" {
			fmt.Fprintf(&patchBuilder, "--- a/%s\n+++ b/%s\n%s\n", f.Filename, f.Filename, f.Patch)
		}
	}
	return board.ReviewDiff{
		ReviewID: strconv.Itoa(num),
		HeadSHA:  pr.Head.SHA,
		BaseSHA:  pr.Base.SHA,
		Patch:    patchBuilder.String(),
		Files:    outFiles,
	}, nil
}

// ListReviewComments fetches inline PR review comments from GitHub.
func (a *Adapter) ListReviewComments(ctx context.Context, actor board.Actor, reviewID string) ([]board.ReviewComment, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return nil, err
	}
	num, err := forgeutil.ParsePositiveInt(reviewID)
	if err != nil {
		return nil, err
	}
	var raw []ghReviewComment
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d/comments", num)),
		Auth:   authFor(tok),
	}, &raw); err != nil {
		return nil, err
	}
	revStr := strconv.Itoa(num)
	out := make([]board.ReviewComment, 0, len(raw))
	for _, c := range raw {
		line := c.Line
		if line == 0 {
			line = c.OriginalLine
		}
		out = append(out, board.ReviewComment{
			ID:       strconv.FormatInt(c.ID, 10),
			ReviewID: revStr,
			Author:   c.User.name(),
			AuthorID: c.User.idString(),
			Body:     c.Body,
			Path:     c.Path,
			Line:     line,
			Side:     c.Side,
			URL:      c.HTMLURL,
			Created:  c.CreatedAt,
			Updated:  c.UpdatedAt,
		})
	}
	return out, nil
}

// SubmitReview posts a GitHub PR review (COMMENT, APPROVE, REQUEST_CHANGES)
// with optional inline comments.
func (a *Adapter) SubmitReview(ctx context.Context, actor board.Actor, reviewID string, in board.ReviewSubmission) error {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return err
	}
	if err := forgeutil.ValidateReviewSubmission(in); err != nil {
		return err
	}
	num, err := forgeutil.ParsePositiveInt(reviewID)
	if err != nil {
		return err
	}

	event := "COMMENT"
	switch in.Action {
	case board.ReviewActionApprove:
		event = "APPROVE"
	case board.ReviewActionRequestChanges:
		event = "REQUEST_CHANGES"
	}

	comments := make([]map[string]any, 0, len(in.Comments))
	for _, c := range in.Comments {
		side := strings.ToUpper(strings.TrimSpace(c.Side))
		if side == "" {
			side = "RIGHT"
		}
		comments = append(comments, map[string]any{
			"path": c.Path,
			"line": c.Line,
			"side": side,
			"body": c.Body,
		})
	}

	payload := map[string]any{
		"event": event,
		"body":  in.Body,
	}
	if in.CommitSHA != "" {
		payload["commit_id"] = in.CommitSHA
	}
	if len(comments) > 0 {
		payload["comments"] = comments
	}

	_, err = forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d/reviews", num)),
		Body:   payload,
		Auth:   authFor(tok),
	}, nil)
	return err
}

// CreateReview opens a new GitHub Pull Request using actor.Token.
func (a *Adapter) CreateReview(ctx context.Context, actor board.Actor, in board.CreateReviewInput) (board.LinkedReview, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.LinkedReview{}, err
	}
	if err := forgeutil.ValidateCreateReview(in); err != nil {
		return board.LinkedReview{}, err
	}
	var created ghPull
	if _, err := forgeutil.DoJSON(ctx, a.client, "github", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.repoAPI("/pulls"),
		Body: map[string]any{
			"title": in.Title,
			"body":  in.Body,
			"head":  in.HeadBranch,
			"base":  in.BaseBranch,
			"draft": in.Draft,
		},
		Auth: authFor(tok),
	}, &created); err != nil {
		return board.LinkedReview{}, err
	}
	return toLinkedReview(created, board.CheckUnknown), nil
}
