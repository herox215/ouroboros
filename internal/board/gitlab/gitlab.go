// Package gitlab implements board.Backend and board.ReviewBackend for GitLab
// projects, supporting GitLab Issue Boards and label-based lanes, incremental
// ETag/updated_after sync, linked Merge Requests with pipeline status, and
// code review operations.
package gitlab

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

// Adapter is a GitLab remote board backend.
type Adapter struct {
	cfg         board.BoardConfig
	baseURL     string
	projectPath string
	tokens      TokenResolver
	client      *http.Client

	mu    sync.Mutex
	cache map[string]board.Item
}

// Register registers the GitLab board provider in reg for board.SourceGitLab.
func Register(reg *board.Registry, tokens TokenResolver, client *http.Client) error {
	return reg.Register(board.SourceGitLab, func(cfg board.BoardConfig) (board.Backend, error) {
		return New(cfg, tokens, client)
	})
}

// New constructs a GitLab board adapter for cfg.
func New(cfg board.BoardConfig, tokens TokenResolver, client *http.Client) (*Adapter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	baseURL, err := accounts.NormalizeBaseURL(accounts.PlatformGitLab, cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", board.ErrInvalidConfig, err)
	}
	return &Adapter{
		cfg:         cfg.Clone(),
		baseURL:     baseURL,
		projectPath: url.PathEscape(strings.TrimSpace(cfg.Repo)),
		tokens:      tokens,
		client:      client,
		cache:       make(map[string]board.Item),
	}, nil
}

func authFor(token string) forgeutil.AuthFunc {
	return func(req *http.Request) {
		if token != "" {
			req.Header.Set("PRIVATE-TOKEN", token)
		}
		req.Header.Set("Accept", "application/json")
	}
}

func (a *Adapter) projectAPI(suffix string) string {
	return fmt.Sprintf("%s/api/v4/projects/%s%s", a.baseURL, a.projectPath, suffix)
}

// --- Wire types ---

type glUser struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

func (u *glUser) name() string {
	if u == nil {
		return ""
	}
	return u.Username
}

func (u *glUser) idString() string {
	if u == nil || u.ID == 0 {
		return ""
	}
	return strconv.FormatInt(u.ID, 10)
}

type glIssue struct {
	IID         int       `json:"iid"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	State       string    `json:"state"`
	WebURL      string    `json:"web_url"`
	Author      *glUser   `json:"author"`
	Labels      []string  `json:"labels"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type glNotePosition struct {
	NewPath string `json:"new_path"`
	OldPath string `json:"old_path"`
	NewLine int    `json:"new_line"`
	OldLine int    `json:"old_line"`
}

type glNote struct {
	ID        int64           `json:"id"`
	Body      string          `json:"body"`
	System    bool            `json:"system"`
	Author    *glUser         `json:"author"`
	Position  *glNotePosition `json:"position"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type glPipeline struct {
	Status string `json:"status"`
}

type glMergeRequest struct {
	IID          int         `json:"iid"`
	Title        string      `json:"title"`
	State        string      `json:"state"`
	SourceBranch string      `json:"source_branch"`
	TargetBranch string      `json:"target_branch"`
	WebURL       string      `json:"web_url"`
	UpdatedAt    time.Time   `json:"updated_at"`
	HeadPipeline *glPipeline `json:"head_pipeline"`
}

type glBoardList struct {
	ID       int64 `json:"id"`
	Position int   `json:"position"`
	Label    *struct {
		Name string `json:"name"`
	} `json:"label"`
}

type glBoard struct {
	ID    int64         `json:"id"`
	Name  string        `json:"name"`
	Lists []glBoardList `json:"lists"`
}

type glDiffRefs struct {
	BaseSHA  string `json:"base_sha"`
	HeadSHA  string `json:"head_sha"`
	StartSHA string `json:"start_sha"`
}

type glChange struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	Diff        string `json:"diff"`
	NewFile     bool   `json:"new_file"`
	RenamedFile bool   `json:"renamed_file"`
	DeletedFile bool   `json:"deleted_file"`
}

type glMRChanges struct {
	IID      int        `json:"iid"`
	DiffRefs glDiffRefs `json:"diff_refs"`
	Changes  []glChange `json:"changes"`
}

// --- Sync ---

// Sync performs incremental synchronization against GitLab using ETag and updated_after.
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
		q.Set("updated_after", cursor.Since.UTC().Format(time.RFC3339))
	}

	issues, etag, notMod, err := a.listIssues(ctx, auth, a.projectAPI("/issues?")+q.Encode(), cursor.ETag)
	if err != nil {
		return board.SyncResult{}, err
	}
	if notMod {
		return board.SyncResult{Cursor: cursor.Clone(), Changed: false}, nil
	}

	lanes, laneLabels, err := a.resolveLanes(ctx, auth)
	if err != nil {
		return board.SyncResult{}, err
	}

	updated := make([]board.Item, 0, len(issues))
	for _, iss := range issues {
		comments, err := a.fetchNotes(ctx, auth, iss.IID)
		if err != nil {
			return board.SyncResult{}, err
		}
		reviews, err := a.fetchRelatedMRs(ctx, auth, iss.IID)
		if err != nil {
			return board.SyncResult{}, err
		}
		updated = append(updated, a.toItem(iss, laneLabels, comments, reviews))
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

func (a *Adapter) listIssues(ctx context.Context, auth forgeutil.AuthFunc, firstURL, etag string) ([]glIssue, string, bool, error) {
	var all []glIssue
	nextURL := firstURL
	var respETag string
	first := true
	for nextURL != "" {
		var page []glIssue
		opt := forgeutil.RequestOptions{Method: http.MethodGet, URL: nextURL, Auth: auth}
		if first {
			opt.ETag = etag
		}
		res, err := forgeutil.DoJSON(ctx, a.client, "gitlab", opt, &page)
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

func (a *Adapter) resolveLanes(ctx context.Context, auth forgeutil.AuthFunc) ([]board.Lane, map[string]string, error) {
	if strings.TrimSpace(a.cfg.Project) == "" {
		return forgeutil.LabelLanes(a.cfg.LaneLabels, "opened", "closed"), a.cfg.LaneLabels, nil
	}
	var boards []glBoard
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.projectAPI("/boards"),
		Auth:   auth,
	}, &boards); err != nil {
		return nil, nil, err
	}
	target := strings.TrimSpace(a.cfg.Project)
	var matched *glBoard
	for i := range boards {
		if strconv.FormatInt(boards[i].ID, 10) == target || strings.EqualFold(strings.TrimSpace(boards[i].Name), target) {
			matched = &boards[i]
			break
		}
	}
	if matched == nil {
		return nil, nil, fmt.Errorf("gitlab board %q not found", a.cfg.Project)
	}
	lanes := []board.Lane{{ID: "opened", Name: "Opened", Order: 0}}
	laneLabels := make(map[string]string, len(matched.Lists))
	for _, list := range matched.Lists {
		if list.Label == nil || strings.TrimSpace(list.Label.Name) == "" {
			continue
		}
		laneID := strconv.FormatInt(list.ID, 10)
		laneLabels[laneID] = list.Label.Name
		lanes = append(lanes, board.Lane{
			ID:    laneID,
			Name:  list.Label.Name,
			Order: len(lanes),
		})
	}
	lanes = append(lanes, board.Lane{ID: "closed", Name: "Closed", Terminal: true, Order: len(lanes)})
	return lanes, laneLabels, nil
}

func (a *Adapter) fetchNotes(ctx context.Context, auth forgeutil.AuthFunc, iid int) ([]board.ItemComment, error) {
	var raw []glNote
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.projectAPI(fmt.Sprintf("/issues/%d/notes?per_page=100", iid)),
		Auth:   auth,
	}, &raw); err != nil {
		return nil, err
	}
	out := make([]board.ItemComment, 0, len(raw))
	for _, n := range raw {
		if n.System {
			continue
		}
		out = append(out, toItemComment(n))
	}
	return out, nil
}

func toItemComment(n glNote) board.ItemComment {
	return board.ItemComment{
		ID:       strconv.FormatInt(n.ID, 10),
		Author:   n.Author.name(),
		AuthorID: n.Author.idString(),
		Body:     n.Body,
		Created:  n.CreatedAt,
		Updated:  n.UpdatedAt,
	}
}

func (a *Adapter) fetchRelatedMRs(ctx context.Context, auth forgeutil.AuthFunc, iid int) ([]board.LinkedReview, error) {
	var mrs []glMergeRequest
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.projectAPI(fmt.Sprintf("/issues/%d/related_merge_requests", iid)),
		Auth:   auth,
	}, &mrs); err != nil {
		return nil, err
	}
	out := make([]board.LinkedReview, 0, len(mrs))
	for _, mr := range mrs {
		out = append(out, toLinkedReview(mr))
	}
	return out, nil
}

func mapPipelineStatus(p *glPipeline) board.CheckState {
	if p == nil {
		return board.CheckUnknown
	}
	switch strings.ToLower(strings.TrimSpace(p.Status)) {
	case "success":
		return board.CheckSuccess
	case "failed", "canceled":
		return board.CheckFailure
	case "pending", "running", "created", "waiting_for_resource", "preparing":
		return board.CheckPending
	default:
		return board.CheckUnknown
	}
}

func toLinkedReview(mr glMergeRequest) board.LinkedReview {
	state := board.ReviewOpen
	switch strings.ToLower(strings.TrimSpace(mr.State)) {
	case "merged":
		state = board.ReviewMerged
	case "closed":
		state = board.ReviewClosed
	}
	return board.LinkedReview{
		ID:         strconv.Itoa(mr.IID),
		Number:     mr.IID,
		Title:      mr.Title,
		State:      state,
		HeadBranch: mr.SourceBranch,
		BaseBranch: mr.TargetBranch,
		CheckState: mapPipelineStatus(mr.HeadPipeline),
		URL:        mr.WebURL,
		Updated:    mr.UpdatedAt,
	}
}

func (a *Adapter) toItem(iss glIssue, laneLabels map[string]string, comments []board.ItemComment, reviews []board.LinkedReview) board.Item {
	laneID := forgeutil.ResolveLabelLane(iss.State, iss.Labels, laneLabels, "opened", "closed")
	return board.Item{
		ID:       strconv.Itoa(iss.IID),
		Key:      fmt.Sprintf("#%d", iss.IID),
		BoardID:  a.cfg.ID,
		Title:    iss.Title,
		Body:     iss.Description,
		LaneID:   laneID,
		URL:      iss.WebURL,
		Author:   iss.Author.name(),
		Labels:   iss.Labels,
		Created:  iss.CreatedAt,
		Updated:  iss.UpdatedAt,
		Comments: comments,
		Reviews:  reviews,
	}
}

// --- Write operations ---

// Create opens a new GitLab issue using actor.Token.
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
		"title":       in.Title,
		"description": in.Body,
	}
	if len(labels) > 0 {
		payload["labels"] = strings.Join(labels, ",")
	}
	var created glIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.projectAPI("/issues"),
		Body:   payload,
		Auth:   authFor(tok),
	}, &created); err != nil {
		return board.Item{}, err
	}
	return a.toItem(created, a.cfg.LaneLabels, nil, nil), nil
}

// Edit updates title, description, and/or labels of a GitLab issue using actor.Token.
func (a *Adapter) Edit(ctx context.Context, actor board.Actor, itemID string, patch board.EditPatch) (board.Item, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.Item{}, err
	}
	iid, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.Item{}, err
	}
	payload := map[string]any{}
	if patch.Title != nil {
		payload["title"] = *patch.Title
	}
	if patch.Body != nil {
		payload["description"] = *patch.Body
	}
	if patch.Labels != nil {
		payload["labels"] = strings.Join(*patch.Labels, ",")
	}
	var updated glIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodPut,
		URL:    a.projectAPI(fmt.Sprintf("/issues/%d", iid)),
		Body:   payload,
		Auth:   authFor(tok),
	}, &updated); err != nil {
		return board.Item{}, err
	}
	return a.toItem(updated, a.cfg.LaneLabels, nil, nil), nil
}

// Move transitions a GitLab issue to laneID (switching lane labels and
// closing/reopening for terminal lanes) using actor.Token.
func (a *Adapter) Move(ctx context.Context, actor board.Actor, itemID, laneID string) (board.Item, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.Item{}, err
	}
	iid, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.Item{}, err
	}
	auth := authFor(tok)

	lanes, laneLabels, err := a.resolveLanes(ctx, auth)
	if err != nil {
		return board.Item{}, err
	}

	var current glIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.projectAPI(fmt.Sprintf("/issues/%d", iid)),
		Auth:   auth,
	}, &current); err != nil {
		return board.Item{}, err
	}

	nextLabels := forgeutil.ApplyLaneLabel(current.Labels, laneID, laneLabels)
	payload := map[string]any{
		"labels": strings.Join(nextLabels, ","),
	}
	if forgeutil.IsTerminalLane(lanes, laneID) {
		if !strings.EqualFold(current.State, "closed") {
			payload["state_event"] = "close"
		}
	} else if strings.EqualFold(current.State, "closed") {
		payload["state_event"] = "reopen"
	}

	var updated glIssue
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodPut,
		URL:    a.projectAPI(fmt.Sprintf("/issues/%d", iid)),
		Body:   payload,
		Auth:   auth,
	}, &updated); err != nil {
		return board.Item{}, err
	}
	return a.toItem(updated, laneLabels, nil, nil), nil
}

// Comment posts a new note on a GitLab issue using actor.Token.
func (a *Adapter) Comment(ctx context.Context, actor board.Actor, itemID, body string) (board.ItemComment, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.ItemComment{}, err
	}
	iid, err := forgeutil.ParsePositiveInt(itemID)
	if err != nil {
		return board.ItemComment{}, err
	}
	var created glNote
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.projectAPI(fmt.Sprintf("/issues/%d/notes", iid)),
		Body:   map[string]string{"body": body},
		Auth:   authFor(tok),
	}, &created); err != nil {
		return board.ItemComment{}, err
	}
	return toItemComment(created), nil
}

// --- ReviewBackend ---

// GetReviewDiff fetches the Merge Request changes and diff refs from GitLab.
func (a *Adapter) GetReviewDiff(ctx context.Context, actor board.Actor, reviewID string) (board.ReviewDiff, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.ReviewDiff{}, err
	}
	iid, err := forgeutil.ParsePositiveInt(reviewID)
	if err != nil {
		return board.ReviewDiff{}, err
	}
	var raw glMRChanges
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.projectAPI(fmt.Sprintf("/merge_requests/%d/changes", iid)),
		Auth:   authFor(tok),
	}, &raw); err != nil {
		return board.ReviewDiff{}, err
	}

	var patchBuilder strings.Builder
	files := make([]board.ReviewFileDiff, 0, len(raw.Changes))
	for _, ch := range raw.Changes {
		status := "modified"
		switch {
		case ch.NewFile:
			status = "added"
		case ch.DeletedFile:
			status = "deleted"
		case ch.RenamedFile:
			status = "renamed"
		}
		files = append(files, board.ReviewFileDiff{
			Path:    ch.NewPath,
			OldPath: ch.OldPath,
			Status:  status,
			Patch:   ch.Diff,
		})
		if ch.Diff != "" {
			fmt.Fprintf(&patchBuilder, "--- a/%s\n+++ b/%s\n%s\n", ch.OldPath, ch.NewPath, ch.Diff)
		}
	}
	return board.ReviewDiff{
		ReviewID: strconv.Itoa(iid),
		HeadSHA:  raw.DiffRefs.HeadSHA,
		BaseSHA:  raw.DiffRefs.BaseSHA,
		Patch:    patchBuilder.String(),
		Files:    files,
	}, nil
}

// ListReviewComments lists non-system notes on a GitLab Merge Request.
func (a *Adapter) ListReviewComments(ctx context.Context, actor board.Actor, reviewID string) ([]board.ReviewComment, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return nil, err
	}
	iid, err := forgeutil.ParsePositiveInt(reviewID)
	if err != nil {
		return nil, err
	}
	var raw []glNote
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodGet,
		URL:    a.projectAPI(fmt.Sprintf("/merge_requests/%d/notes?per_page=100", iid)),
		Auth:   authFor(tok),
	}, &raw); err != nil {
		return nil, err
	}
	revStr := strconv.Itoa(iid)
	out := make([]board.ReviewComment, 0, len(raw))
	for _, n := range raw {
		if n.System {
			continue
		}
		rc := board.ReviewComment{
			ID:       strconv.FormatInt(n.ID, 10),
			ReviewID: revStr,
			Author:   n.Author.name(),
			AuthorID: n.Author.idString(),
			Body:     n.Body,
			Created:  n.CreatedAt,
			Updated:  n.UpdatedAt,
		}
		if n.Position != nil {
			rc.Path = n.Position.NewPath
			if n.Position.NewLine > 0 {
				rc.Line = n.Position.NewLine
				rc.Side = "RIGHT"
			} else if n.Position.OldLine > 0 {
				rc.Line = n.Position.OldLine
				rc.Side = "LEFT"
			}
		}
		out = append(out, rc)
	}
	return out, nil
}

// SubmitReview posts a GitLab Merge Request review:
//   - approve: POST /merge_requests/{iid}/approve (plus optional note)
//   - comment / request_changes: POST /merge_requests/{iid}/notes
//   - inline comments: POST /merge_requests/{iid}/discussions
func (a *Adapter) SubmitReview(ctx context.Context, actor board.Actor, reviewID string, in board.ReviewSubmission) error {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return err
	}
	if err := forgeutil.ValidateReviewSubmission(in); err != nil {
		return err
	}
	iid, err := forgeutil.ParsePositiveInt(reviewID)
	if err != nil {
		return err
	}
	auth := authFor(tok)

	if in.Action == board.ReviewActionApprove {
		payload := map[string]any{}
		if in.CommitSHA != "" {
			payload["sha"] = in.CommitSHA
		}
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
			Method: http.MethodPost,
			URL:    a.projectAPI(fmt.Sprintf("/merge_requests/%d/approve", iid)),
			Body:   payload,
			Auth:   auth,
		}, nil); err != nil {
			return err
		}
	}

	if body := strings.TrimSpace(in.Body); body != "" {
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
			Method: http.MethodPost,
			URL:    a.projectAPI(fmt.Sprintf("/merge_requests/%d/notes", iid)),
			Body:   map[string]string{"body": body},
			Auth:   auth,
		}, nil); err != nil {
			return err
		}
	}

	if len(in.Comments) > 0 {
		var mrChanges glMRChanges
		if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
			Method: http.MethodGet,
			URL:    a.projectAPI(fmt.Sprintf("/merge_requests/%d/changes", iid)),
			Auth:   auth,
		}, &mrChanges); err != nil {
			return err
		}
		for _, c := range in.Comments {
			pos := map[string]any{
				"position_type": "text",
				"base_sha":      mrChanges.DiffRefs.BaseSHA,
				"start_sha":     mrChanges.DiffRefs.StartSHA,
				"head_sha":      mrChanges.DiffRefs.HeadSHA,
				"old_path":      c.Path,
				"new_path":      c.Path,
			}
			if strings.EqualFold(c.Side, "LEFT") {
				pos["old_line"] = c.Line
			} else {
				pos["new_line"] = c.Line
			}
			if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
				Method: http.MethodPost,
				URL:    a.projectAPI(fmt.Sprintf("/merge_requests/%d/discussions", iid)),
				Body: map[string]any{
					"body":     c.Body,
					"position": pos,
				},
				Auth: auth,
			}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// CreateReview opens a new GitLab Merge Request using actor.Token.
func (a *Adapter) CreateReview(ctx context.Context, actor board.Actor, in board.CreateReviewInput) (board.LinkedReview, error) {
	tok, err := forgeutil.RequireActorToken(actor)
	if err != nil {
		return board.LinkedReview{}, err
	}
	if err := forgeutil.ValidateCreateReview(in); err != nil {
		return board.LinkedReview{}, err
	}
	title := in.Title
	if in.Draft && !strings.HasPrefix(strings.ToLower(title), "draft:") {
		title = "Draft: " + title
	}
	var created glMergeRequest
	if _, err := forgeutil.DoJSON(ctx, a.client, "gitlab", forgeutil.RequestOptions{
		Method: http.MethodPost,
		URL:    a.projectAPI("/merge_requests"),
		Body: map[string]any{
			"title":         title,
			"description":   in.Body,
			"source_branch": in.HeadBranch,
			"target_branch": in.BaseBranch,
		},
		Auth: authFor(tok),
	}, &created); err != nil {
		return board.LinkedReview{}, err
	}
	return toLinkedReview(created), nil
}
