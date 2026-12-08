// Package gitea implements board.Backend and board.ReviewBackend for Gitea
// repositories, supporting both native Gitea Projects and label-based lanes,
// incremental ETag/since sync, linked Pull Requests, and code reviews.
package gitea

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

// Adapter is a Gitea remote board backend.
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

// Register registers the Gitea board provider in reg for board.SourceGitea.
func Register(reg *board.Registry, tokens TokenResolver, client *http.Client) error {
	return reg.Register(board.SourceGitea, func(cfg board.BoardConfig) (board.Backend, error) {
		return New(cfg, tokens, client)
	})
}

// New constructs a Gitea board adapter for cfg.
func New(cfg board.BoardConfig, tokens TokenResolver, client *http.Client) (*Adapter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	baseURL, err := accounts.NormalizeBaseURL(accounts.PlatformGitea, cfg.BaseURL)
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
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("Accept", "application/json")
	}
}

func (a *Adapter) repoAPI(suffix string) string {
	return fmt.Sprintf("%s/api/v1/repos/%s/%s%s", a.baseURL, url.PathEscape(a.owner), url.PathEscape(a.repo), suffix)
}

// --- Wire types ---

type gtUser struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	Username string `json:"username"`
}

func (u *gtUser) name() string {
	if u == nil {
		return ""
	}
	if u.Login != "" {
		return u.Login
	}
	return u.Username
}

func (u *gtUser) idString() string {
	if u == nil || u.ID == 0 {
		return ""
	}
	return strconv.FormatInt(u.ID, 10)
}

type gtLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type gtIssue struct {
	ID          int64     `json:"id"`
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	User        *gtUser   `json:"user"`
	Labels      []gtLabel `json:"labels"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
}

type gtComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	User      *gtUser   `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type gtPRBranch struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type gtPull struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	Merged    bool       `json:"merged"`
	HTMLURL   string     `json:"html_url"`
	Head      gtPRBranch `json:"head"`
	Base      gtPRBranch `json:"base"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type gtStatus struct {
	State string `json:"state"`
}

type gtProject struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

type gtProjectColumn struct {
	ID      int64  `json:"id"`
	Title   string `json:"title"`
	Sorting int    `json:"sorting"`
}

type gtFileDiff struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	Patch            string `json:"patch"`
}

type gtReview struct {
	ID          int64     `json:"id"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	User        *gtUser   `json:"user"`
	SubmittedAt time.Time `json:"submitted_at"`
}

type gtReviewComment struct {
	ID           int64     `json:"id"`
	Body         string    `json:"body"`
	Path         string    `json:"path"`
	Position     int       `json:"position"`
	OriginalLine int       `json:"original_position"`
	HTMLURL      string    `json:"html_url"`
	User         *gtUser   `json:"user"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// --- Sync ---

// Sync performs incremental synchronization against Gitea using ETag and since.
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
	q.Set("type", "issues")
	q.Set("limit", "50")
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

	lanes, colByIssue, err := a.resolveLanes(ctx, auth)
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
		item := a.toItem(iss, colByIssue, comments, linkedPRs[iss.Number])
		updated = append(updated, item)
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

func (a *Adapter) listIssues(ctx context.Context, auth forgeutil.AuthFunc, firstURL, etag string) ([]gtIssue, string, bool, error) {
	var all []gtIssue
	nextURL := firstURL
	var respETag string
	first := true
	for nextURL != "" {
		var page []gtIssue
		opt := forgeutil.RequestOptions{Method: http.MethodGet, URL: nextURL, Auth: auth}
		if first {
			opt.ETag = etag
		}
		res, err := forgeutil.DoJSON(ctx, a.client, "gitea", opt, &page)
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
	projID, err := a.findProjectID(ctx, auth)
	if err != nil {
		return nil, nil, err
	}
	var cols []gtProjectColumn
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    fmt.Sprintf("%s/api/v1/projects/%d/columns", a.baseURL, projID),
		Auth:   auth,
	}, &cols); err != nil {
		return nil, nil, err
	}
	lanes := make([]board.Lane, 0, len(cols))
	colByIssue := make(map[int]string)
	for i, c := range cols {
		colID := strconv.FormatInt(c.ID, 10)
		lower := strings.ToLower(strings.TrimSpace(c.Title))
		lanes = append(lanes, board.Lane{
			ID:       colID,
			Name:     c.Title,
			Terminal: lower == "done" || lower == "closed",
			Order:    i,
		})
		var colIssues []gtIssue
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
			Method: http.MethodGet,
			URL:    fmt.Sprintf("%s/api/v1/projects/columns/%d/items", a.baseURL, c.ID),
			Auth:   auth,
		}, &colIssues); err != nil {
			return nil, nil, err
		}
		for _, ci := range colIssues {
			colByIssue[ci.Number] = colID
		}
	}
	return lanes, colByIssue, nil
}

func (a *Adapter) findProjectID(ctx context.Context, auth forgeutil.AuthFunc) (int64, error) {
	if id, err := strconv.ParseInt(strings.TrimSpace(a.cfg.Project), 10, 64); err == nil && id > 0 {
		return id, nil
	}
	var projects []gtProject
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI("/projects"),
		Auth:   auth,
	}, &projects); err != nil {
		return 0, err
	}
	for _, p := range projects {
		if strings.EqualFold(strings.TrimSpace(p.Title), strings.TrimSpace(a.cfg.Project)) {
			return p.ID, nil
		}
	}
	return 0, fmt.Errorf("gitea project %q not found", a.cfg.Project)
}

func (a *Adapter) fetchComments(ctx context.Context, auth forgeutil.AuthFunc, number int) ([]board.ItemComment, error) {
	var raw []gtComment
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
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

func toItemComment(c gtComment) board.ItemComment {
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
	var pulls []gtPull
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI("/pulls?state=all&limit=50"),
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
	var st gtStatus
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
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

func toLinkedReview(pr gtPull, check board.CheckState) board.LinkedReview {
	state := board.ReviewOpen
	if pr.Merged {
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

func (a *Adapter) toItem(iss gtIssue, colByIssue map[int]string, comments []board.ItemComment, reviews []board.LinkedReview) board.Item {
	labels := make([]string, 0, len(iss.Labels))
	for _, l := range iss.Labels {
		labels = append(labels, l.Name)
	}
	laneID := colByIssue[iss.Number]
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

func (a *Adapter) resolveLabelIDs(ctx context.Context, auth forgeutil.AuthFunc, names []string) ([]int64, error) {
	if len(names) == 0 {
		return []int64{}, nil
	}
	var repoLabels []gtLabel
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI("/labels"),
		Auth:   auth,
	}, &repoLabels); err != nil {
		return nil, err
	}
	byName := make(map[string]int64, len(repoLabels))
	for _, l := range repoLabels {
		byName[strings.ToLower(strings.TrimSpace(l.Name))] = l.ID
	}
	ids := make([]int64, 0, len(names))
	for _, n := range names {
		if id, ok := byName[strings.ToLower(strings.TrimSpace(n))]; ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// Create opens a new issue in Gitea using actor.Token.
func (a *Adapter) Create(ctx context.Context, actor board.Actor, in board.CreateInput) (board.Item, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.Item{}, err
	}
	if strings.TrimSpace(in.Title) == "" {
		return board.Item{}, fmt.Errorf("%w: title is required", board.ErrInvalidConfig)
	}
	auth := authFor(tok)
	labels := forgeutil.MergeLabels(in.Labels, in.LaneID, a.cfg.LaneLabels)
	payload := map[string]any{
		"title": in.Title,
		"body":  in.Body,
	}
	if len(labels) > 0 {
		ids, err := a.resolveLabelIDs(ctx, auth, labels)
		if err != nil {
			return board.Item{}, err
		}
		if len(ids) > 0 {
			payload["labels"] = ids
		}
	}
	var created gtIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.repoAPI("/issues"),
		Body:   payload,
		Auth:   auth,
	}, &created); err != nil {
		return board.Item{}, err
	}
	return a.toItem(created, nil, nil, nil), nil
}

// Edit updates title, body, and/or labels of an issue using actor.Token.
func (a *Adapter) Edit(ctx context.Context, actor board.Actor, itemID string, patch board.EditPatch) (board.Item, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.Item{}, err
	}
	num, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.Item{}, err
	}
	auth := authFor(tok)
	var updated gtIssue
	body := map[string]any{}
	if patch.Title != nil {
		body["title"] = *patch.Title
	}
	if patch.Body != nil {
		body["body"] = *patch.Body
	}
	if len(body) > 0 {
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
			Method: http.MethodPatch,
			URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
			Body:   body,
			Auth:   auth,
		}, &updated); err != nil {
			return board.Item{}, err
		}
	}
	if patch.Labels != nil {
		ids, err := a.resolveLabelIDs(ctx, auth, *patch.Labels)
		if err != nil {
			return board.Item{}, err
		}
		var newLabels []gtLabel
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
			Method: http.MethodPut,
			URL:    a.repoAPI(fmt.Sprintf("/issues/%d/labels", num)),
			Body:   map[string]any{"labels": ids},
			Auth:   auth,
		}, &newLabels); err != nil {
			return board.Item{}, err
		}
		if updated.Number == 0 {
			if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
				Method: http.MethodGet,
				URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
				Auth:   auth,
			}, &updated); err != nil {
				return board.Item{}, err
			}
		}
		updated.Labels = newLabels
	}
	return a.toItem(updated, nil, nil, nil), nil
}

// Move transitions an issue to laneID (switching project column or lane label
// and closing/reopening for terminal lanes) using actor.Token.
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

	var current gtIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
		Auth:   auth,
	}, &current); err != nil {
		return board.Item{}, err
	}

	var colByIssue map[int]string
	lanes := forgeutil.LabelLanes(a.cfg.LaneLabels, "open", "closed")
	if strings.TrimSpace(a.cfg.Project) != "" {
		colID, err := forgeutil.ParsePositiveInt(laneID)
		if err != nil {
			return board.Item{}, err
		}
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
			Method: http.MethodPost,
			URL:    fmt.Sprintf("%s/api/v1/projects/columns/%d/items", a.baseURL, colID),
			Body:   map[string]any{"issue_id": current.ID},
			Auth:   auth,
		}, nil); err != nil {
			return board.Item{}, err
		}
		colByIssue = map[int]string{num: laneID}
	} else {
		existing := make([]string, 0, len(current.Labels))
		for _, l := range current.Labels {
			existing = append(existing, l.Name)
		}
		nextLabels := forgeutil.ApplyLaneLabel(existing, laneID, a.cfg.LaneLabels)
		ids, err := a.resolveLabelIDs(ctx, auth, nextLabels)
		if err != nil {
			return board.Item{}, err
		}
		var updatedLabels []gtLabel
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
			Method: http.MethodPut,
			URL:    a.repoAPI(fmt.Sprintf("/issues/%d/labels", num)),
			Body:   map[string]any{"labels": ids},
			Auth:   auth,
		}, &updatedLabels); err != nil {
			return board.Item{}, err
		}
		current.Labels = updatedLabels
	}

	wantState := "open"
	if forgeutil.IsTerminalLane(lanes, laneID) {
		wantState = "closed"
	}
	if !strings.EqualFold(current.State, wantState) {
		var patched gtIssue
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
			Method: http.MethodPatch,
			URL:    a.repoAPI(fmt.Sprintf("/issues/%d", num)),
			Body:   map[string]any{"state": wantState},
			Auth:   auth,
		}, &patched); err != nil {
			return board.Item{}, err
		}
		current = patched
	}
	return a.toItem(current, colByIssue, nil, nil), nil
}

// Comment posts a new issue comment in Gitea using actor.Token.
func (a *Adapter) Comment(ctx context.Context, actor board.Actor, itemID, body string) (board.ItemComment, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.ItemComment{}, err
	}
	num, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.ItemComment{}, err
	}
	var created gtComment
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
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

// GetReviewDiff fetches the unified diff and per-file changes for a Gitea PR.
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

	var pr gtPull
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d", num)),
		Auth:   auth,
	}, &pr); err != nil {
		return board.ReviewDiff{}, err
	}

	diffRes, err := forgeutil.Do(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d.diff", num)),
		Auth:   auth,
	})
	if err != nil {
		return board.ReviewDiff{}, err
	}

	var files []gtFileDiff
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d/files", num)),
		Auth:   auth,
	}, &files); err != nil {
		return board.ReviewDiff{}, err
	}

	outFiles := make([]board.ReviewFileDiff, 0, len(files))
	for _, f := range files {
		outFiles = append(outFiles, board.ReviewFileDiff{
			Path:    f.Filename,
			OldPath: f.PreviousFilename,
			Status:  f.Status,
			Patch:   f.Patch,
		})
	}
	return board.ReviewDiff{
		ReviewID: strconv.Itoa(num),
		HeadSHA:  pr.Head.SHA,
		BaseSHA:  pr.Base.SHA,
		Patch:    string(diffRes.Body),
		Files:    outFiles,
	}, nil
}

// ListReviewComments lists reviews and inline review comments on a Gitea PR.
func (a *Adapter) ListReviewComments(ctx context.Context, actor board.Actor, reviewID string) ([]board.ReviewComment, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return nil, err
	}
	num, err := forgeutil.ParsePositiveInt(reviewID)
	if err != nil {
		return nil, err
	}
	auth := authFor(tok)

	var reviews []gtReview
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d/reviews", num)),
		Auth:   auth,
	}, &reviews); err != nil {
		return nil, err
	}

	var out []board.ReviewComment
	revStr := strconv.Itoa(num)
	for _, r := range reviews {
		if strings.TrimSpace(r.Body) != "" {
			out = append(out, board.ReviewComment{
				ID:       strconv.FormatInt(r.ID, 10),
				ReviewID: revStr,
				Author:   r.User.name(),
				AuthorID: r.User.idString(),
				Body:     r.Body,
				URL:      r.HTMLURL,
				Created:  r.SubmittedAt,
				Updated:  r.SubmittedAt,
			})
		}
		var inline []gtReviewComment
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
			Method: http.MethodGet,
			URL:    a.repoAPI(fmt.Sprintf("/pulls/%d/reviews/%d/comments", num, r.ID)),
			Auth:   auth,
		}, &inline); err != nil {
			return nil, err
		}
		for _, c := range inline {
			line := c.Position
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
				URL:      c.HTMLURL,
				Created:  c.CreatedAt,
				Updated:  c.UpdatedAt,
			})
		}
	}
	return out, nil
}

// SubmitReview posts a Gitea PR review (COMMENT, APPROVED, REQUEST_CHANGES)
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
		event = "APPROVED"
	case board.ReviewActionRequestChanges:
		event = "REQUEST_CHANGES"
	}

	comments := make([]map[string]any, 0, len(in.Comments))
	for _, c := range in.Comments {
		entry := map[string]any{
			"path": c.Path,
			"body": c.Body,
		}
		if strings.EqualFold(c.Side, "LEFT") {
			entry["old_position"] = c.Line
		} else {
			entry["new_position"] = c.Line
		}
		comments = append(comments, entry)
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

	_, err = forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.repoAPI(fmt.Sprintf("/pulls/%d/reviews", num)),
		Body:   payload,
		Auth:   authFor(tok),
	}, nil)
	return err
}

// CreateReview opens a new Pull Request in Gitea using actor.Token.
func (a *Adapter) CreateReview(ctx context.Context, actor board.Actor, in board.CreateReviewInput) (board.LinkedReview, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.LinkedReview{}, err
	}
	if err := forgeutil.ValidateCreateReview(in); err != nil {
		return board.LinkedReview{}, err
	}
	var created gtPull
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitea", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.repoAPI("/pulls"),
		Body: map[string]any{
			"title": in.Title,
			"body":  in.Body,
			"head":  in.HeadBranch,
			"base":  in.BaseBranch,
		},
		Auth: authFor(tok),
	}, &created); err != nil {
		return board.LinkedReview{}, err
	}
	return toLinkedReview(created, board.CheckUnknown), nil
}
