// Package forgeutil provides shared HTTP, ETag, pagination, label-lane,
// issue-reference, and event-diff helpers for remote git-forge board adapters
// (Gitea, GitHub, GitLab).
package forgeutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/board"
)

// TokenResolver looks up the secret API token for a configured account ID.
// It matches accounts.Store.Token directly.
type TokenResolver func(accountID string) (string, error)

// AuthFunc applies platform-specific authentication and standard headers to req.
type AuthFunc func(req *http.Request)

// RequestOptions configures a single HTTP request executed by Do or DoJSON.
type RequestOptions struct {
	Method  string
	URL     string
	Body    any
	ETag    string
	Headers map[string]string
	Auth    AuthFunc
}

// Response holds the decoded HTTP response metadata and body bytes.
type Response struct {
	StatusCode  int
	Body        []byte
	Header      http.Header
	ETag        string
	NotModified bool
}

// APIError represents a non-2xx HTTP error returned by a remote git forge.
// It intentionally never includes request credentials or tokens.
type APIError struct {
	Provider   string
	StatusCode int
	Message    string
	RateLimit  string
	RetryAfter string
}

// Error formats the API error without leaking any credentials.
func (e *APIError) Error() string {
	var b strings.Builder
	if e.Provider != "" {
		b.WriteString(e.Provider)
		b.WriteByte(' ')
	}
	fmt.Fprintf(&b, "HTTP %d", e.StatusCode)
	if e.RateLimit != "" {
		fmt.Fprintf(&b, " (rate limited; %s)", e.RateLimit)
	}
	if e.RetryAfter != "" {
		fmt.Fprintf(&b, " [retry-after: %s]", e.RetryAfter)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	return b.String()
}

// Unwrap maps common HTTP status codes to domain sentinel errors.
func (e *APIError) Unwrap() error {
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return accounts.ErrUnauthorized
	case http.StatusNotFound:
		return board.ErrItemNotFound
	default:
		return nil
	}
}

const maxResponseBytes = 10 << 20 // 10 MiB

var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

// ClientOrDefault returns client if non-nil, otherwise the shared default client.
func ClientOrDefault(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return defaultHTTPClient
}

// ResolveReadToken returns the token for accountID using resolver.
// An empty accountID returns an empty token (unauthenticated read).
func ResolveReadToken(resolver TokenResolver, accountID string) (string, error) {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return "", nil
	}
	if resolver == nil {
		return "", fmt.Errorf("read account %q configured but token resolver is nil", id)
	}
	return resolver(id)
}

// RequireActorToken enforces fail-closed write authentication using actor.Token.
func RequireActorToken(actor board.Actor) (string, error) {
	tok := strings.TrimSpace(actor.Token)
	if tok == "" {
		return "", fmt.Errorf("%w: missing actor token for board write", accounts.ErrUnauthorized)
	}
	return tok, nil
}

// Do executes an HTTP request and handles ETag 304 responses and structured
// error reporting without ever leaking tokens.
func Do(ctx context.Context, client *http.Client, provider string, opt RequestOptions) (Response, error) {
	var bodyReader io.Reader
	if opt.Body != nil {
		b, err := json.Marshal(opt.Body)
		if err != nil {
			return Response{}, fmt.Errorf("%s encode request: %w", provider, err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, opt.Method, opt.URL, bodyReader)
	if err != nil {
		return Response{}, fmt.Errorf("%s build request: %w", provider, err)
	}
	if opt.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if opt.ETag != "" {
		req.Header.Set("If-None-Match", opt.ETag)
	}
	for k, v := range opt.Headers {
		req.Header.Set(k, v)
	}
	if opt.Auth != nil {
		opt.Auth(req)
	}

	resp, err := ClientOrDefault(client).Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("%s request failed: %w", provider, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return Response{
			StatusCode:  resp.StatusCode,
			Header:      resp.Header.Clone(),
			ETag:        strings.TrimSpace(resp.Header.Get("ETag")),
			NotModified: true,
		}, nil
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return Response{}, fmt.Errorf("%s read response: %w", provider, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Response{}, formatAPIError(provider, resp.StatusCode, resp.Header, raw)
	}

	return Response{
		StatusCode: resp.StatusCode,
		Body:       raw,
		Header:     resp.Header.Clone(),
		ETag:       strings.TrimSpace(resp.Header.Get("ETag")),
	}, nil
}

// DoJSON executes an HTTP request and unmarshals the JSON response into dst
// when the status is 2xx and dst is non-nil.
func DoJSON(ctx context.Context, client *http.Client, provider string, opt RequestOptions, dst any) (Response, error) {
	res, err := Do(ctx, client, provider, opt)
	if err != nil || res.NotModified || dst == nil || len(bytes.TrimSpace(res.Body)) == 0 {
		return res, err
	}
	if err := json.Unmarshal(res.Body, dst); err != nil {
		return res, fmt.Errorf("%s decode response: %w", provider, err)
	}
	return res, nil
}

func formatAPIError(provider string, status int, hdr http.Header, body []byte) *APIError {
	apiErr := &APIError{
		Provider:   provider,
		StatusCode: status,
		RetryAfter: strings.TrimSpace(hdr.Get("Retry-After")),
	}
	if status == http.StatusTooManyRequests || strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")) == "0" {
		reset := strings.TrimSpace(hdr.Get("X-RateLimit-Reset"))
		if reset != "" {
			apiErr.RateLimit = "reset=" + reset
		} else {
			apiErr.RateLimit = "remaining=0"
		}
	}
	apiErr.Message = extractErrorMessage(body)
	return apiErr
}

func extractErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var payload struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &payload); err == nil {
		if msg := strings.TrimSpace(payload.Message); msg != "" {
			return truncateMsg(msg)
		}
		if msg := strings.TrimSpace(payload.Error); msg != "" {
			return truncateMsg(msg)
		}
	}
	return truncateMsg(string(trimmed))
}

func truncateMsg(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// NextLink extracts the rel="next" URL from an RFC 5988 Link header.
func NextLink(linkHeader string) string {
	m := linkNextRe.FindStringSubmatch(linkHeader)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}

// SplitRepo splits an "owner/name" repository slug into its two non-empty parts.
func SplitRepo(repo string) (owner, name string, err error) {
	parts := strings.Split(strings.TrimSpace(repo), "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", fmt.Errorf("%w: repo %q must be in owner/name format", board.ErrInvalidConfig, repo)
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
}

// ParsePositiveInt parses a positive integer ID, trimming leading "#", "!", or whitespace.
func ParsePositiveInt(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, "#!")
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid numeric id %q", raw)
	}
	return n, nil
}

// LabelLanes builds deterministic dynamic lanes from cfg.LaneLabels plus open
// and terminal closed lanes.
func LabelLanes(laneLabels map[string]string, openID, closedID string) []board.Lane {
	lanes := []board.Lane{
		{ID: openID, Name: titleCaseID(openID), Order: 0},
	}
	keys := make([]string, 0, len(laneLabels))
	for k := range laneLabels {
		if k == "" || k == openID || k == closedID {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		lanes = append(lanes, board.Lane{
			ID:    k,
			Name:  titleCaseID(k),
			Order: len(lanes),
		})
	}
	lanes = append(lanes, board.Lane{
		ID:       closedID,
		Name:     titleCaseID(closedID),
		Terminal: true,
		Order:    len(lanes),
	})
	return lanes
}

func titleCaseID(id string) string {
	parts := strings.FieldsFunc(id, func(r rune) bool {
		return r == '_' || r == '-' || r == ' '
	})
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

// ResolveLabelLane determines an item's lane ID from its open/closed state and labels.
func ResolveLabelLane(state string, labels []string, laneLabels map[string]string, openID, closedID string) string {
	if strings.EqualFold(strings.TrimSpace(state), "closed") {
		return closedID
	}
	keys := make([]string, 0, len(laneLabels))
	for k := range laneLabels {
		if k == "" || k == openID || k == closedID {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, laneID := range keys {
		want := strings.TrimSpace(laneLabels[laneID])
		if want == "" {
			continue
		}
		for _, lbl := range labels {
			if strings.EqualFold(strings.TrimSpace(lbl), want) {
				return laneID
			}
		}
	}
	return openID
}

// ApplyLaneLabel removes any labels mapped to other lanes in laneLabels and
// adds the label for targetLaneID if mapped, preserving all non-lane labels.
func ApplyLaneLabel(existing []string, targetLaneID string, laneLabels map[string]string) []string {
	laneSet := make(map[string]struct{}, len(laneLabels))
	for _, lbl := range laneLabels {
		if trimmed := strings.ToLower(strings.TrimSpace(lbl)); trimmed != "" {
			laneSet[trimmed] = struct{}{}
		}
	}
	out := make([]string, 0, len(existing)+1)
	for _, lbl := range existing {
		trimmed := strings.TrimSpace(lbl)
		if trimmed == "" {
			continue
		}
		if _, isLane := laneSet[strings.ToLower(trimmed)]; !isLane {
			out = append(out, trimmed)
		}
	}
	if target := strings.TrimSpace(laneLabels[targetLaneID]); target != "" {
		out = append(out, target)
	}
	return out
}

// IsTerminalLane reports whether laneID is a terminal (closing) lane.
func IsTerminalLane(lanes []board.Lane, laneID string) bool {
	for _, l := range lanes {
		if l.ID == laneID {
			return l.Terminal
		}
	}
	lower := strings.ToLower(strings.TrimSpace(laneID))
	return lower == "closed" || lower == "done"
}

// MergeLabels combines base labels with the lane label for laneID (if mapped),
// deduplicating case-insensitively while preserving order.
func MergeLabels(base []string, laneID string, laneLabels map[string]string) []string {
	seen := make(map[string]struct{}, len(base)+1)
	out := make([]string, 0, len(base)+1)
	add := func(lbl string) {
		trimmed := strings.TrimSpace(lbl)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	for _, lbl := range base {
		add(lbl)
	}
	if target := strings.TrimSpace(laneLabels[laneID]); target != "" {
		add(target)
	}
	return out
}

var (
	hashIssueRe   = regexp.MustCompile(`(?:^|[^a-zA-Z0-9])#(\d+)\b`)
	branchIssueRe = regexp.MustCompile(`(?i)(?:^|[/\-_])(?:issue|ticket|fix|feat|bug|gh)[/\-_]?(\d+)\b`)
)

// ReferencedIssueNumbers extracts deduplicated, sorted issue numbers mentioned
// across title, body, or branch name (e.g. "Closes #42", "#7", "fix/issue-42").
func ReferencedIssueNumbers(texts ...string) []int {
	seen := make(map[int]struct{})
	for _, text := range texts {
		for _, m := range hashIssueRe.FindAllStringSubmatch(text, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				seen[n] = struct{}{}
			}
		}
		for _, m := range branchIssueRe.FindAllStringSubmatch(text, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				seen[n] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

const snapshotCursorKey = "snapshot"

type itemSnapshot struct {
	LaneID   string            `json:"l"`
	Comments map[string]bool   `json:"c,omitempty"`
	Reviews  map[string]string `json:"r,omitempty"`
}

type syncSnapshot struct {
	Items map[string]itemSnapshot `json:"items,omitempty"`
}

func reviewRevision(r board.LinkedReview) string {
	return fmt.Sprintf("%s|%s|%s", r.State, r.CheckState, r.Updated.UTC().Format(time.RFC3339Nano))
}

func buildItemSnapshot(it board.Item) itemSnapshot {
	snap := itemSnapshot{LaneID: it.LaneID}
	if len(it.Comments) > 0 {
		snap.Comments = make(map[string]bool, len(it.Comments))
		for _, c := range it.Comments {
			snap.Comments[c.ID] = true
		}
	}
	if len(it.Reviews) > 0 {
		snap.Reviews = make(map[string]string, len(it.Reviews))
		for _, r := range it.Reviews {
			snap.Reviews[r.ID] = reviewRevision(r)
		}
	}
	return snap
}

// DiffEvents compares items against the previous snapshot stored in
// prevCursor.Extra["snapshot"] and returns normalized BoardEvents plus an
// updated SyncCursor containing the new snapshot, ETag, and Since timestamp.
func DiffEvents(boardID string, prevCursor board.SyncCursor, items []board.Item, etag string) ([]board.BoardEvent, board.SyncCursor) {
	var prev syncSnapshot
	hasPrev := false
	if raw := prevCursor.Extra[snapshotCursorKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &prev); err == nil && prev.Items != nil {
			hasPrev = true
		}
	}

	nextSnap := syncSnapshot{
		Items: make(map[string]itemSnapshot, len(items)),
	}
	var events []board.BoardEvent
	maxUpdated := prevCursor.Since

	for _, it := range items {
		if it.Updated.After(maxUpdated) {
			maxUpdated = it.Updated
		}
		nextSnap.Items[it.ID] = buildItemSnapshot(it)
		if !hasPrev {
			continue
		}
		old, existed := prev.Items[it.ID]
		if !existed {
			events = append(events, board.BoardEvent{
				Kind:     board.EventItemCreated,
				BoardID:  boardID,
				ItemID:   it.ID,
				LaneID:   it.LaneID,
				Author:   it.Author,
				Text:     it.Title,
				At:       it.Created,
				Revision: it.Updated.UTC().Format(time.RFC3339Nano),
			})
			for _, c := range it.Comments {
				events = append(events, board.BoardEvent{
					Kind:      board.EventComment,
					BoardID:   boardID,
					ItemID:    it.ID,
					LaneID:    it.LaneID,
					CommentID: c.ID,
					ReviewID:  c.ReviewID,
					Author:    c.Author,
					AuthorID:  c.AuthorID,
					Text:      c.Body,
					At:        c.Created,
				})
			}
			for _, r := range it.Reviews {
				events = append(events, board.BoardEvent{
					Kind:     board.EventReviewUpdated,
					BoardID:  boardID,
					ItemID:   it.ID,
					LaneID:   it.LaneID,
					ReviewID: r.ID,
					Text:     r.Title,
					At:       r.Updated,
					Revision: reviewRevision(r),
				})
			}
			continue
		}
		if it.LaneID != old.LaneID {
			events = append(events, board.BoardEvent{
				Kind:       board.EventLaneEnter,
				BoardID:    boardID,
				ItemID:     it.ID,
				LaneID:     it.LaneID,
				FromLaneID: old.LaneID,
				At:         it.Updated,
				Revision:   it.LaneID + "@" + it.Updated.UTC().Format(time.RFC3339Nano),
			})
		}
		for _, c := range it.Comments {
			if !old.Comments[c.ID] {
				events = append(events, board.BoardEvent{
					Kind:      board.EventComment,
					BoardID:   boardID,
					ItemID:    it.ID,
					LaneID:    it.LaneID,
					CommentID: c.ID,
					ReviewID:  c.ReviewID,
					Author:    c.Author,
					AuthorID:  c.AuthorID,
					Text:      c.Body,
					At:        c.Created,
				})
			}
		}
		for _, r := range it.Reviews {
			rev := reviewRevision(r)
			if old.Reviews[r.ID] != rev {
				events = append(events, board.BoardEvent{
					Kind:     board.EventReviewUpdated,
					BoardID:  boardID,
					ItemID:   it.ID,
					LaneID:   it.LaneID,
					ReviewID: r.ID,
					Text:     r.Title,
					At:       r.Updated,
					Revision: rev,
				})
			}
		}
	}

	nextExtra := maps.Clone(prevCursor.Extra)
	if nextExtra == nil {
		nextExtra = make(map[string]string, 1)
	}
	snapBytes, _ := json.Marshal(nextSnap)
	nextExtra[snapshotCursorKey] = string(snapBytes)

	nextCursor := board.SyncCursor{
		Since: maxUpdated,
		ETag:  etag,
		Extra: nextExtra,
	}
	return events, nextCursor
}

// MergeCachedItems merges updated items into cache (keyed by Item.ID) and
// returns a sorted slice of all items.
func MergeCachedItems(cache map[string]board.Item, updated []board.Item) []board.Item {
	for _, it := range updated {
		cache[it.ID] = it.Clone()
	}
	out := make([]board.Item, 0, len(cache))
	for _, it := range cache {
		out = append(out, it.Clone())
	}
	slices.SortFunc(out, func(a, b board.Item) int {
		na, erra := ParsePositiveInt(a.ID)
		nb, errb := ParsePositiveInt(b.ID)
		if erra == nil && errb == nil {
			return na - nb
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// ValidateReviewSubmission validates a ReviewSubmission using its Validate method.
func ValidateReviewSubmission(in board.ReviewSubmission) error {
	return in.Validate()
}

// ValidateCreateReview validates common fields of CreateReviewInput.
func ValidateCreateReview(in board.CreateReviewInput) error {
	if strings.TrimSpace(in.Title) == "" {
		return errors.New("review title is required")
	}
	if strings.TrimSpace(in.HeadBranch) == "" {
		return errors.New("head_branch is required")
	}
	if strings.TrimSpace(in.BaseBranch) == "" {
		return errors.New("base_branch is required")
	}
	return nil
}
