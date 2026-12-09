// Package board provides the Multi-Board v2 domain model, provider registry,
// runtime state stores, and Single-Source-of-Truth board.Service.
package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Source identifies the backing provider of a board.
type Source string

const (
	SourceLocal    Source = "local"
	SourceMarkdown Source = "markdown"
	SourceGitea    Source = "gitea"
	SourceGitHub   Source = "github"
	SourceGitLab   Source = "gitlab"
)

// Valid reports whether s is a supported board source.
func (s Source) Valid() bool {
	switch s {
	case SourceLocal, SourceMarkdown, SourceGitea, SourceGitHub, SourceGitLab:
		return true
	}
	return false
}

// IsRemote reports whether s is a remote git-forge board source.
func (s Source) IsRemote() bool {
	switch s {
	case SourceGitea, SourceGitHub, SourceGitLab:
		return true
	}
	return false
}

// EventKind classifies a board event that can trigger rules.
type EventKind string

const (
	EventLaneEnter     EventKind = "lane_enter"
	EventItemCreated   EventKind = "item_created"
	EventReviewUpdated EventKind = "review_updated"
	EventComment       EventKind = "comment"
)

// Valid reports whether k is a supported board event kind.
func (k EventKind) Valid() bool {
	switch k {
	case EventLaneEnter, EventItemCreated, EventReviewUpdated, EventComment:
		return true
	}
	return false
}

// ReviewState represents the lifecycle state of a linked PR/MR.
type ReviewState string

const (
	ReviewOpen   ReviewState = "open"
	ReviewMerged ReviewState = "merged"
	ReviewClosed ReviewState = "closed"
)

// CheckState represents the aggregated CI/check status of a linked PR/MR.
type CheckState string

const (
	CheckPending CheckState = "pending"
	CheckSuccess CheckState = "success"
	CheckFailure CheckState = "failure"
	CheckUnknown CheckState = "unknown"
)

// Sentinel errors for the Multi-Board v2 domain and stores.
var (
	ErrBoardNotFound   = errors.New("board not found")
	ErrItemNotFound    = errors.New("board item not found")
	ErrInvalidConfig   = errors.New("invalid board config")
	ErrInvalidRule     = errors.New("invalid trigger rule")
	ErrDuplicateSource = errors.New("board source already registered")
	ErrUnknownSource   = errors.New("board source not registered")
)

// BoardConfig describes a configured board and its source, workspace, and
// automation rules. ListenMentions defaults to true when omitted in JSON.
type BoardConfig struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Source         Source            `json:"source"`
	Path           string            `json:"path,omitempty"`
	BaseURL        string            `json:"base_url,omitempty"`
	Repo           string            `json:"repo,omitempty"`
	Project        string            `json:"project,omitempty"`
	ReadAccount    string            `json:"read_account,omitempty"`
	Workspace      string            `json:"workspace,omitempty"`
	LaneLabels     map[string]string `json:"lane_labels,omitempty"`
	ListenMentions bool              `json:"listen_mentions"`
	Rules          []TriggerRule     `json:"rules,omitempty"`
}

// UnmarshalJSON decodes a BoardConfig, defaulting ListenMentions to true when
// the listen_mentions field is omitted.
func (c *BoardConfig) UnmarshalJSON(data []byte) error {
	type alias BoardConfig
	aux := struct {
		*alias
		ListenMentions *bool `json:"listen_mentions"`
	}{
		alias: (*alias)(c),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.ListenMentions == nil {
		c.ListenMentions = true
	} else {
		c.ListenMentions = *aux.ListenMentions
	}
	return nil
}

// Clone returns a deep copy of c.
func (c BoardConfig) Clone() BoardConfig {
	c.LaneLabels = maps.Clone(c.LaneLabels)
	c.Rules = slices.Clone(c.Rules)
	return c
}

// Validate checks that c is well-formed and safe to persist.
func (c BoardConfig) Validate() error {
	if !ValidBoardID(c.ID) {
		return fmt.Errorf("%w: invalid board id %q", ErrInvalidConfig, c.ID)
	}
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidConfig)
	}
	if !c.Source.Valid() {
		return fmt.Errorf("%w: unsupported source %q", ErrInvalidConfig, c.Source)
	}
	switch c.Source {
	case SourceMarkdown:
		if strings.TrimSpace(c.Path) == "" {
			return fmt.Errorf("%w: markdown board requires path", ErrInvalidConfig)
		}
	case SourceGitea:
		if strings.TrimSpace(c.BaseURL) == "" {
			return fmt.Errorf("%w: gitea board requires base_url", ErrInvalidConfig)
		}
		if !validRepoSlug(c.Repo) {
			return fmt.Errorf("%w: gitea board requires repo in owner/name format", ErrInvalidConfig)
		}
	case SourceGitHub, SourceGitLab:
		if !validRepoSlug(c.Repo) {
			return fmt.Errorf("%w: %s board requires repo in owner/name format", ErrInvalidConfig, c.Source)
		}
	}
	seenRules := make(map[string]struct{}, len(c.Rules))
	for _, r := range c.Rules {
		if err := r.Validate(); err != nil {
			return err
		}
		if _, dup := seenRules[r.ID]; dup {
			return fmt.Errorf("%w: duplicate rule id %q", ErrInvalidRule, r.ID)
		}
		seenRules[r.ID] = struct{}{}
	}
	return nil
}

// ValidBoardID reports whether id is a non-empty, filesystem-safe board identifier
// matching [a-zA-Z0-9][a-zA-Z0-9._-]*.
func ValidBoardID(id string) bool {
	if id == "" || len(id) > 64 || strings.Contains(id, "..") {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if !isAlphaNum && ch != '.' && ch != '_' && ch != '-' {
			return false
		}
	}
	return true
}

func validRepoSlug(repo string) bool {
	repo = strings.TrimSpace(repo)
	parts := strings.Split(repo, "/")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			return false
		}
	}
	return true
}

// Lane represents a dynamic column/stage on a board.
type Lane struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Terminal bool   `json:"terminal,omitempty"`
	Order    int    `json:"order"`
}

// Standard lane IDs for local boards.
const (
	New      = "new"
	Ready    = "ready"
	Progress = "progress"
	Blocked  = "blocked"
	Done     = "done"
)

// Columns are the standard lane IDs in display order for local boards.
var Columns = []string{New, Ready, Progress, Blocked, Done}

// DefaultLocalLanes returns the standard lanes for a local board.
func DefaultLocalLanes() []Lane {
	return []Lane{
		{ID: New, Name: "New", Order: 0},
		{ID: Ready, Name: "Ready", Order: 1},
		{ID: Progress, Name: "In Progress", Order: 2},
		{ID: Blocked, Name: "Blocked", Order: 3},
		{ID: Done, Name: "Done", Terminal: true, Order: 4},
	}
}

// Item is a single ticket/issue on a board.
type Item struct {
	ID       string         `json:"id"`
	Key      string         `json:"key"`
	BoardID  string         `json:"board_id"`
	Title    string         `json:"title"`
	Body     string         `json:"body,omitempty"`
	LaneID   string         `json:"lane_id"`
	URL      string         `json:"url,omitempty"`
	Author   string         `json:"author,omitempty"`
	Labels   []string       `json:"labels,omitempty"`
	Created  time.Time      `json:"created,omitzero"`
	Updated  time.Time      `json:"updated,omitzero"`
	Comments []ItemComment  `json:"comments,omitempty"`
	Reviews  []LinkedReview `json:"reviews,omitempty"`
}

// Clone returns a deep copy of it.
func (it Item) Clone() Item {
	it.Labels = slices.Clone(it.Labels)
	it.Comments = slices.Clone(it.Comments)
	it.Reviews = slices.Clone(it.Reviews)
	return it
}

// ItemComment is a comment or review note attached to an Item.
type ItemComment struct {
	ID       string    `json:"id"`
	Author   string    `json:"author,omitempty"`
	AuthorID string    `json:"author_id,omitempty"`
	Body     string    `json:"body"`
	URL      string    `json:"url,omitempty"`
	Created  time.Time `json:"created,omitzero"`
	Updated  time.Time `json:"updated,omitzero"`
	IsReview bool      `json:"is_review,omitempty"`
	ReviewID string    `json:"review_id,omitempty"`
}

// LinkedReview represents a pull request or merge request linked to an Item.
type LinkedReview struct {
	ID         string      `json:"id"`
	Number     int         `json:"number,omitempty"`
	Title      string      `json:"title"`
	State      ReviewState `json:"state"`
	HeadBranch string      `json:"head_branch,omitempty"`
	BaseBranch string      `json:"base_branch,omitempty"`
	CheckState CheckState  `json:"check_state,omitempty"`
	URL        string      `json:"url,omitempty"`
	Updated    time.Time   `json:"updated,omitzero"`
}

// TriggerRule defines an agent automation rule evaluated on board events.
type TriggerRule struct {
	ID      string    `json:"id"`
	Name    string    `json:"name,omitempty"`
	Enabled bool      `json:"enabled"`
	Event   EventKind `json:"event"`
	LaneID  string    `json:"lane_id,omitempty"`
	AgentID string    `json:"agent_id"`
	Prompt  string    `json:"prompt"`
}

// Validate checks that r has all required fields and a supported event kind.
func (r TriggerRule) Validate() error {
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidRule)
	}
	if !r.Event.Valid() {
		return fmt.Errorf("%w: unsupported event %q", ErrInvalidRule, r.Event)
	}
	if strings.TrimSpace(r.AgentID) == "" {
		return fmt.Errorf("%w: agent_id is required", ErrInvalidRule)
	}
	if strings.TrimSpace(r.Prompt) == "" {
		return fmt.Errorf("%w: prompt is required", ErrInvalidRule)
	}
	return nil
}

// Matches reports whether r is enabled and matches ev.
func (r TriggerRule) Matches(ev BoardEvent) bool {
	if !r.Enabled || r.Event != ev.Kind {
		return false
	}
	if r.LaneID != "" && r.LaneID != ev.LaneID {
		return false
	}
	return true
}

// BoardEvent represents a normalized change detected during board sync.
type BoardEvent struct {
	Kind       EventKind `json:"kind"`
	BoardID    string    `json:"board_id"`
	ItemID     string    `json:"item_id"`
	LaneID     string    `json:"lane_id,omitempty"`
	FromLaneID string    `json:"from_lane_id,omitempty"`
	CommentID  string    `json:"comment_id,omitempty"`
	ReviewID   string    `json:"review_id,omitempty"`
	Author     string    `json:"author,omitempty"`
	AuthorID   string    `json:"author_id,omitempty"`
	Text       string    `json:"text,omitempty"`
	At         time.Time `json:"at,omitzero"`
	Revision   string    `json:"revision,omitempty"`
}

// DedupKey returns a deterministic deduplication key for ev.
func (e BoardEvent) DedupKey() string {
	return strings.Join([]string{
		string(e.Kind),
		e.BoardID,
		e.ItemID,
		e.LaneID,
		e.CommentID,
		e.ReviewID,
		e.Revision,
	}, "|")
}
