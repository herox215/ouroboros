package forgeutil

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/accounts"
	"ouroboros/internal/board"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom read") }
func (errReader) Close() error             { return nil }

func TestAPIErrorAndHelpers(t *testing.T) {
	e401 := &APIError{Provider: "gitea", StatusCode: 401, Message: "bad creds"}
	if !errors.Is(e401, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized unwrap")
	}
	if !strings.Contains(e401.Error(), "gitea HTTP 401: bad creds") {
		t.Fatalf("unexpected error string: %s", e401.Error())
	}

	e404 := &APIError{StatusCode: 404}
	if !errors.Is(e404, board.ErrItemNotFound) {
		t.Fatalf("expected ErrItemNotFound unwrap")
	}
	if e404.Error() != "HTTP 404" {
		t.Fatalf("unexpected error string: %s", e404.Error())
	}

	e429 := &APIError{Provider: "github", StatusCode: 429, RateLimit: "reset=123", RetryAfter: "60", Message: "slow down"}
	if errors.Unwrap(e429) != nil {
		t.Fatalf("expected nil unwrap for 429")
	}
	if !strings.Contains(e429.Error(), "rate limited; reset=123") || !strings.Contains(e429.Error(), "retry-after: 60") {
		t.Fatalf("unexpected 429 string: %s", e429.Error())
	}
}

func TestTokenHelpersAndClientOrDefault(t *testing.T) {
	if ClientOrDefault(nil) == nil {
		t.Fatal("expected default client")
	}
	custom := &http.Client{}
	if ClientOrDefault(custom) != custom {
		t.Fatal("expected custom client")
	}

	tok, err := ResolveReadToken(nil, "")
	if err != nil || tok != "" {
		t.Fatalf("expected empty token for empty accountID, got %q %v", tok, err)
	}
	if _, err := ResolveReadToken(nil, "acc-1"); err == nil {
		t.Fatal("expected error when resolver is nil")
	}
	tok, err = ResolveReadToken(func(id string) (string, error) { return "tok-" + id, nil }, "acc-1")
	if err != nil || tok != "tok-acc-1" {
		t.Fatalf("unexpected resolved token: %q %v", tok, err)
	}

	if _, err := RequireActorToken(board.Actor{}); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	tok, err = RequireActorToken(board.Actor{Token: " secret-tok "})
	if err != nil || tok != "secret-tok" {
		t.Fatalf("unexpected actor token: %q %v", tok, err)
	}
}

func TestDoAndDoJSON(t *testing.T) {
	var seenAuth, seenETag, seenExtra string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenETag = r.Header.Get("If-None-Match")
		seenExtra = r.Header.Get("X-Custom")
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(`{"name":"ok"}`))
		case "/304":
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
		case "/err-json-msg":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "999")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"rate limit exceeded"}`))
		case "/err-json-err":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"too many"}`))
		case "/err-raw":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(strings.Repeat("x", 250)))
		case "/err-empty":
			w.WriteHeader(http.StatusInternalServerError)
		case "/bad-json":
			_, _ = w.Write([]byte(`{invalid`))
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	var out struct {
		Name string `json:"name"`
	}
	res, err := DoJSON(ctx, srv.Client(), "test", RequestOptions{
		Method:  http.MethodPost,
		URL:     srv.URL + "/ok",
		Body:    map[string]string{"a": "b"},
		ETag:    `"v0"`,
		Headers: map[string]string{"X-Custom": "1"},
		Auth:    func(r *http.Request) { r.Header.Set("Authorization", "Bearer secret") },
	}, &out)
	if err != nil || out.Name != "ok" || res.ETag != `"v1"` {
		t.Fatalf("unexpected ok result: %+v %+v %v", res, out, err)
	}
	if seenAuth != "Bearer secret" || seenETag != `"v0"` || seenExtra != "1" {
		t.Fatalf("headers not forwarded: auth=%q etag=%q extra=%q", seenAuth, seenETag, seenExtra)
	}

	res, err = DoJSON(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodGet, URL: srv.URL + "/304", ETag: `"v1"`}, &out)
	if err != nil || !res.NotModified {
		t.Fatalf("expected 304 NotModified, got %+v %v", res, err)
	}

	_, err = DoJSON(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodGet, URL: srv.URL + "/err-json-msg"}, &out)
	if err == nil || !errors.Is(err, accounts.ErrUnauthorized) || !strings.Contains(err.Error(), "reset=999") {
		t.Fatalf("unexpected err-json-msg: %v", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("token leaked in error: %v", err)
	}

	_, err = DoJSON(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodGet, URL: srv.URL + "/err-json-err"}, &out)
	if err == nil || !strings.Contains(err.Error(), "remaining=0") || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("unexpected err-json-err: %v", err)
	}

	_, err = DoJSON(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodGet, URL: srv.URL + "/err-raw"}, &out)
	if err == nil || !strings.HasSuffix(err.Error(), "...") {
		t.Fatalf("expected truncated error, got %v", err)
	}

	_, err = DoJSON(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodGet, URL: srv.URL + "/err-empty"}, &out)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("unexpected err-empty: %v", err)
	}

	_, err = DoJSON(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodGet, URL: srv.URL + "/bad-json"}, &out)
	if err == nil || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("expected decode error, got %v", err)
	}

	// Encode error (unmarshalable channel)
	_, err = Do(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodPost, URL: srv.URL + "/ok", Body: make(chan int)})
	if err == nil || !strings.Contains(err.Error(), "encode request") {
		t.Fatalf("expected encode error, got %v", err)
	}

	// Build request error (invalid URL)
	_, err = Do(ctx, srv.Client(), "test", RequestOptions{Method: http.MethodGet, URL: "://bad-url"})
	if err == nil || !strings.Contains(err.Error(), "build request") {
		t.Fatalf("expected build request error, got %v", err)
	}

	// Transport error
	errClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial fail")
	})}
	_, err = Do(ctx, errClient, "test", RequestOptions{Method: http.MethodGet, URL: "http://example.invalid"})
	if err == nil || !strings.Contains(err.Error(), "request failed") {
		t.Fatalf("expected request failed error, got %v", err)
	}

	// Read body error
	readErrClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: errReader{}}, nil
	})}
	_, err = Do(ctx, readErrClient, "test", RequestOptions{Method: http.MethodGet, URL: "http://example.invalid"})
	if err == nil || !strings.Contains(err.Error(), "read response") {
		t.Fatalf("expected read response error, got %v", err)
	}
	_ = io.EOF
}

func TestNextLinkSplitRepoAndParseInt(t *testing.T) {
	if got := NextLink(`<https://api.example.com/issues?page=2>; rel="next", <https://api.example.com/issues?page=5>; rel="last"`); got != "https://api.example.com/issues?page=2" {
		t.Fatalf("unexpected NextLink: %q", got)
	}
	if got := NextLink(`<https://api.example.com/issues?page=5>; rel="last"`); got != "" {
		t.Fatalf("expected empty NextLink, got %q", got)
	}

	owner, name, err := SplitRepo("acme/widget")
	if err != nil || owner != "acme" || name != "widget" {
		t.Fatalf("unexpected SplitRepo: %q %q %v", owner, name, err)
	}
	if _, _, err := SplitRepo("invalid"); !errors.Is(err, board.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}

	n, err := ParsePositiveInt("#42")
	if err != nil || n != 42 {
		t.Fatalf("unexpected ParsePositiveInt: %d %v", n, err)
	}
	n, err = ParsePositiveInt("!7")
	if err != nil || n != 7 {
		t.Fatalf("unexpected ParsePositiveInt: %d %v", n, err)
	}
	if _, err := ParsePositiveInt("0"); err == nil {
		t.Fatal("expected error for 0")
	}
}

func TestLabelLanesAndLabels(t *testing.T) {
	laneLabels := map[string]string{
		"in_progress": "status/in-progress",
		"ready":       "status/ready",
		"open":        "ignored",
		"":            "ignored-empty",
		"empty_val":   "",
	}
	lanes := LabelLanes(laneLabels, "open", "closed")
	if len(lanes) != 5 || lanes[0].ID != "open" || lanes[1].ID != "empty_val" || lanes[2].ID != "in_progress" || lanes[3].ID != "ready" || !lanes[4].Terminal {
		t.Fatalf("unexpected lanes: %+v", lanes)
	}
	if lanes[2].Name != "In Progress" {
		t.Fatalf("unexpected lane name: %q", lanes[2].Name)
	}

	if got := ResolveLabelLane("closed", []string{"status/ready"}, laneLabels, "open", "closed"); got != "closed" {
		t.Fatalf("expected closed, got %q", got)
	}
	if got := ResolveLabelLane("open", []string{"bug", "STATUS/READY"}, laneLabels, "open", "closed"); got != "ready" {
		t.Fatalf("expected ready, got %q", got)
	}
	if got := ResolveLabelLane("open", []string{"bug"}, laneLabels, "open", "closed"); got != "open" {
		t.Fatalf("expected open, got %q", got)
	}

	applied := ApplyLaneLabel([]string{"bug", "", "status/ready"}, "in_progress", laneLabels)
	if len(applied) != 2 || applied[0] != "bug" || applied[1] != "status/in-progress" {
		t.Fatalf("unexpected applied labels: %v", applied)
	}

	if !IsTerminalLane(lanes, "closed") || IsTerminalLane(lanes, "ready") || !IsTerminalLane(nil, "done") {
		t.Fatal("unexpected IsTerminalLane behavior")
	}

	merged := MergeLabels([]string{"bug", "", "BUG"}, "ready", laneLabels)
	if len(merged) != 2 || merged[0] != "bug" || merged[1] != "status/ready" {
		t.Fatalf("unexpected merged labels: %v", merged)
	}
}

func TestReferencedIssueNumbers(t *testing.T) {
	nums := ReferencedIssueNumbers("Fixes #12 and #7", "feat/issue-42-auth", "also closes #12")
	if len(nums) != 3 || nums[0] != 7 || nums[1] != 12 || nums[2] != 42 {
		t.Fatalf("unexpected issue numbers: %v", nums)
	}
	if got := ReferencedIssueNumbers("no refs here"); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
}

func TestDiffEventsAndMergeCachedItems(t *testing.T) {
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)

	item1 := board.Item{
		ID: "1", Key: "#1", BoardID: "b1", Title: "First", LaneID: "open",
		Created: t1, Updated: t1,
		Comments: []board.ItemComment{{ID: "c1", Author: "alice", AuthorID: "10", Body: "hi", Created: t1}},
		Reviews:  []board.LinkedReview{{ID: "100", Title: "PR 1", State: board.ReviewOpen, CheckState: board.CheckPending, Updated: t1}},
	}

	// First sync: baseline, no events.
	events, cur1 := DiffEvents("b1", board.SyncCursor{}, []board.Item{item1}, `"e1"`)
	if len(events) != 0 || cur1.ETag != `"e1"` || !cur1.Since.Equal(t1) {
		t.Fatalf("unexpected baseline sync: events=%d cur=%+v", len(events), cur1)
	}

	// Second sync: item1 moves lane, gets comment + review update; item2 is created with comment + review.
	item1Updated := item1.Clone()
	item1Updated.LaneID = "in_progress"
	item1Updated.Updated = t2
	item1Updated.Comments = append(item1Updated.Comments, board.ItemComment{ID: "c2", Author: "bob", AuthorID: "20", Body: "update", Created: t2})
	item1Updated.Reviews[0].CheckState = board.CheckSuccess
	item1Updated.Reviews[0].Updated = t2

	item2 := board.Item{
		ID: "2", Key: "#2", BoardID: "b1", Title: "Second", LaneID: "open", Author: "carol",
		Created: t2, Updated: t2,
		Comments: []board.ItemComment{{ID: "c3", Author: "carol", AuthorID: "30", Body: "new comment", Created: t2}},
		Reviews:  []board.LinkedReview{{ID: "200", Title: "PR 2", State: board.ReviewOpen, CheckState: board.CheckUnknown, Updated: t2}},
	}

	events, cur2 := DiffEvents("b1", cur1, []board.Item{item1Updated, item2}, `"e2"`)
	if len(events) != 6 || !cur2.Since.Equal(t2) {
		t.Fatalf("expected 6 events, got %d: %+v", len(events), events)
	}
	kinds := map[board.EventKind]int{}
	for _, ev := range events {
		kinds[ev.Kind]++
	}
	if kinds[board.EventLaneEnter] != 1 || kinds[board.EventItemCreated] != 1 || kinds[board.EventComment] != 2 || kinds[board.EventReviewUpdated] != 2 {
		t.Fatalf("unexpected event counts: %+v", kinds)
	}

	// MergeCachedItems sorting (numeric + non-numeric fallback)
	cache := map[string]board.Item{}
	merged := MergeCachedItems(cache, []board.Item{{ID: "10"}, {ID: "2"}, {ID: "abc"}})
	if len(merged) != 3 || merged[0].ID != "2" || merged[1].ID != "10" || merged[2].ID != "abc" {
		t.Fatalf("unexpected merged order: %+v", merged)
	}
}

func TestValidationHelpers(t *testing.T) {
	if err := ValidateReviewSubmission(board.ReviewSubmission{Action: board.ReviewActionApprove}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ValidateCreateReview(board.CreateReviewInput{}); err == nil {
		t.Fatal("expected title error")
	}
	if err := ValidateCreateReview(board.CreateReviewInput{Title: "T"}); err == nil {
		t.Fatal("expected head_branch error")
	}
	if err := ValidateCreateReview(board.CreateReviewInput{Title: "T", HeadBranch: "feat"}); err == nil {
		t.Fatal("expected base_branch error")
	}
	if err := ValidateCreateReview(board.CreateReviewInput{Title: "T", HeadBranch: "feat", BaseBranch: "main"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
