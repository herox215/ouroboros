package board

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"
)

// Actor identifies the agent and account executing a board write operation.
// Remote adapters must authenticate strictly using this Actor's credentials.
type Actor struct {
	AgentID   string `json:"agent_id,omitempty"`
	Handle    string `json:"handle,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	Token     string `json:"-"`
}

// SyncCursor carries provider-specific incremental synchronization state.
type SyncCursor struct {
	Since time.Time         `json:"since,omitzero"`
	ETag  string            `json:"etag,omitempty"`
	Extra map[string]string `json:"extra,omitempty"`
}

// Clone returns a deep copy of c.
func (c SyncCursor) Clone() SyncCursor {
	c.Extra = maps.Clone(c.Extra)
	return c
}

// SyncResult is returned by Backend.Sync with the current board state and any
// normalized events detected since the previous cursor.
type SyncResult struct {
	Lanes   []Lane
	Items   []Item
	Events  []BoardEvent
	Cursor  SyncCursor
	Changed bool
}

// CreateInput holds fields for creating a new board item.
type CreateInput struct {
	Title  string
	Body   string
	LaneID string
	Labels []string
}

// EditPatch holds optional fields for updating an existing board item.
// Nil fields are left unchanged.
type EditPatch struct {
	Title  *string
	Body   *string
	Labels *[]string
}

// Backend is the pluggable provider interface implemented by every board
// source (local, markdown, gitea, github, gitlab).
type Backend interface {
	Sync(ctx context.Context, cursor SyncCursor) (SyncResult, error)
	Create(ctx context.Context, actor Actor, in CreateInput) (Item, error)
	Edit(ctx context.Context, actor Actor, itemID string, patch EditPatch) (Item, error)
	Move(ctx context.Context, actor Actor, itemID, laneID string) (Item, error)
	Comment(ctx context.Context, actor Actor, itemID, body string) (ItemComment, error)
}

// ReviewAction specifies the decision of a submitted code review.
type ReviewAction string

const (
	ReviewActionComment        ReviewAction = "comment"
	ReviewActionApprove        ReviewAction = "approve"
	ReviewActionRequestChanges ReviewAction = "request_changes"
)

// Valid reports whether a is a supported review action.
func (a ReviewAction) Valid() bool {
	switch a {
	case ReviewActionComment, ReviewActionApprove, ReviewActionRequestChanges:
		return true
	}
	return false
}

// ReviewFileDiff describes the diff of a single file in a PR/MR.
type ReviewFileDiff struct {
	Path    string `json:"path"`
	OldPath string `json:"old_path,omitempty"`
	Status  string `json:"status,omitempty"`
	Patch   string `json:"patch,omitempty"`
}

// ReviewDiff holds the unified diff and per-file patches of a PR/MR.
type ReviewDiff struct {
	ReviewID string           `json:"review_id"`
	HeadSHA  string           `json:"head_sha,omitempty"`
	BaseSHA  string           `json:"base_sha,omitempty"`
	Patch    string           `json:"patch,omitempty"`
	Files    []ReviewFileDiff `json:"files,omitempty"`
}

// ReviewComment is a review or inline diff comment on a PR/MR.
type ReviewComment struct {
	ID       string    `json:"id"`
	ReviewID string    `json:"review_id"`
	Author   string    `json:"author,omitempty"`
	AuthorID string    `json:"author_id,omitempty"`
	Body     string    `json:"body"`
	Path     string    `json:"path,omitempty"`
	Line     int       `json:"line,omitempty"`
	Side     string    `json:"side,omitempty"`
	URL      string    `json:"url,omitempty"`
	Created  time.Time `json:"created,omitzero"`
	Updated  time.Time `json:"updated,omitzero"`
}

// InlineComment specifies a file/line review comment included in a submission.
type InlineComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side,omitempty"`
	Body string `json:"body"`
}

// ReviewSubmission holds the payload for submitting a PR/MR review.
type ReviewSubmission struct {
	Action    ReviewAction    `json:"action"`
	Body      string          `json:"body,omitempty"`
	CommitSHA string          `json:"commit_sha,omitempty"`
	Comments  []InlineComment `json:"comments,omitempty"`
}

// Validate checks that s has a valid action and well-formed inline comments.
func (s ReviewSubmission) Validate() error {
	if !s.Action.Valid() {
		return fmt.Errorf("invalid review action %q", s.Action)
	}
	if s.Action == ReviewActionComment && strings.TrimSpace(s.Body) == "" && len(s.Comments) == 0 {
		return fmt.Errorf("comment review requires a body or inline comments")
	}
	for i, c := range s.Comments {
		if strings.TrimSpace(c.Path) == "" || c.Line <= 0 || strings.TrimSpace(c.Body) == "" {
			return fmt.Errorf("inline comment %d requires path, positive line, and body", i)
		}
	}
	return nil
}

// CreateReviewInput holds parameters for opening a new PR/MR linked to an item.
type CreateReviewInput struct {
	ItemID     string
	Title      string
	Body       string
	HeadBranch string
	BaseBranch string
	Draft      bool
}

// ReviewBackend is an optional interface implemented by remote git-forge
// backends (Gitea, GitHub, GitLab) that support PR/MR review operations.
type ReviewBackend interface {
	GetReviewDiff(ctx context.Context, actor Actor, reviewID string) (ReviewDiff, error)
	ListReviewComments(ctx context.Context, actor Actor, reviewID string) ([]ReviewComment, error)
	SubmitReview(ctx context.Context, actor Actor, reviewID string, in ReviewSubmission) error
	CreateReview(ctx context.Context, actor Actor, in CreateReviewInput) (LinkedReview, error)
}
