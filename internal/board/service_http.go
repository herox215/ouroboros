package board

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"

	"ouroboros/internal/accounts"
	"ouroboros/internal/worktree"
)

const maxHTTPBody = 8 << 20

const profileHeader = "Ouro-Profile"

type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

var errorCodes = []struct {
	code   string
	target error
	status int
}{
	{"board_not_found", ErrBoardNotFound, http.StatusNotFound},
	{"item_not_found", ErrItemNotFound, http.StatusNotFound},
	{"invalid_config", ErrInvalidConfig, http.StatusBadRequest},
	{"invalid_rule", ErrInvalidRule, http.StatusBadRequest},
	{"unknown_source", ErrUnknownSource, http.StatusBadRequest},
	{"review_unsupported", ErrReviewUnsupported, http.StatusBadRequest},
	{"unauthorized", accounts.ErrUnauthorized, http.StatusForbidden},
	{"account_not_found", accounts.ErrNotFound, http.StatusNotFound},
	{"invalid_platform", accounts.ErrInvalidPlatform, http.StatusBadRequest},
}

func writeJSON(w http.ResponseWriter, out any, err error) {
	if err != nil {
		status := http.StatusConflict
		payload := apiError{Error: err.Error()}
		for _, ec := range errorCodes {
			if errors.Is(err, ec.target) {
				status = ec.status
				payload.Code = ec.code
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if out == nil {
		_, _ = w.Write([]byte("{}\n"))
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	if err := json.NewDecoder(io.LimitReader(r.Body, maxHTTPBody)).Decode(dst); err != nil {
		writeJSON(w, nil, fmt.Errorf("%w: invalid JSON body: %v", ErrInvalidConfig, err))
		return false
	}
	return true
}

type (
	createItemRequest struct {
		AgentID string      `json:"agent_id,omitempty"`
		Input   CreateInput `json:"input"`
	}
	editItemRequest struct {
		AgentID string    `json:"agent_id,omitempty"`
		Patch   EditPatch `json:"patch"`
	}
	moveItemRequest struct {
		AgentID string `json:"agent_id,omitempty"`
		LaneID  string `json:"lane_id"`
	}
	commentItemRequest struct {
		AgentID string `json:"agent_id,omitempty"`
		Body    string `json:"body"`
	}
	submitReviewRequest struct {
		AgentID    string           `json:"agent_id,omitempty"`
		Submission ReviewSubmission `json:"submission"`
	}
	createReviewRequest struct {
		AgentID string            `json:"agent_id,omitempty"`
		Input   CreateReviewInput `json:"input"`
	}
	toggleRuleRequest struct {
		Enabled bool `json:"enabled"`
	}
	renameAccountRequest struct {
		Name string `json:"name"`
	}
	cleanupWorktreeRequest struct {
		Force bool `json:"force"`
	}
)

// Handler returns an http.Handler serving all board and account endpoints as
// JSON under /boards/... and /accounts/... for mounting on ouro.sock.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()

	// Boards
	mux.HandleFunc("GET /boards", func(w http.ResponseWriter, _ *http.Request) {
		out, err := s.ListBoards()
		writeJSON(w, out, err)
	})
	mux.HandleFunc("POST /boards", func(w http.ResponseWriter, r *http.Request) {
		var cfg BoardConfig
		if readJSON(w, r, &cfg) {
			out, err := s.SaveBoard(cfg)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("GET /boards/{boardID}", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.GetBoard(r.PathValue("boardID"))
		writeJSON(w, out, err)
	})
	mux.HandleFunc("PUT /boards/{boardID}", func(w http.ResponseWriter, r *http.Request) {
		var cfg BoardConfig
		if readJSON(w, r, &cfg) {
			cfg.ID = r.PathValue("boardID")
			out, err := s.SaveBoard(cfg)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("DELETE /boards/{boardID}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, nil, s.DeleteBoard(r.PathValue("boardID")))
	})
	mux.HandleFunc("POST /boards/{boardID}/sync", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.SyncBoard(r.Context(), r.PathValue("boardID"))
		writeJSON(w, out, err)
	})

	// Items
	mux.HandleFunc("GET /boards/{boardID}/items/{itemID}", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.GetItem(r.PathValue("boardID"), r.PathValue("itemID"))
		writeJSON(w, out, err)
	})
	mux.HandleFunc("POST /boards/{boardID}/items", func(w http.ResponseWriter, r *http.Request) {
		var req createItemRequest
		if readJSON(w, r, &req) {
			out, err := s.CreateItem(r.Context(), r.PathValue("boardID"), req.AgentID, req.Input)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("PATCH /boards/{boardID}/items/{itemID}", func(w http.ResponseWriter, r *http.Request) {
		var req editItemRequest
		if readJSON(w, r, &req) {
			out, err := s.EditItem(r.Context(), r.PathValue("boardID"), req.AgentID, r.PathValue("itemID"), req.Patch)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("POST /boards/{boardID}/items/{itemID}/move", func(w http.ResponseWriter, r *http.Request) {
		var req moveItemRequest
		if readJSON(w, r, &req) {
			out, err := s.MoveItem(r.Context(), r.PathValue("boardID"), req.AgentID, r.PathValue("itemID"), req.LaneID)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("POST /boards/{boardID}/items/{itemID}/comments", func(w http.ResponseWriter, r *http.Request) {
		var req commentItemRequest
		if readJSON(w, r, &req) {
			out, err := s.CommentItem(r.Context(), r.PathValue("boardID"), req.AgentID, r.PathValue("itemID"), req.Body)
			writeJSON(w, out, err)
		}
	})

	// Reviews
	mux.HandleFunc("GET /boards/{boardID}/reviews/{reviewID}/diff", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.GetReviewDiff(r.Context(), r.PathValue("boardID"), r.URL.Query().Get("agent_id"), r.PathValue("reviewID"))
		writeJSON(w, out, err)
	})
	mux.HandleFunc("GET /boards/{boardID}/reviews/{reviewID}/comments", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.ListReviewComments(r.Context(), r.PathValue("boardID"), r.URL.Query().Get("agent_id"), r.PathValue("reviewID"))
		writeJSON(w, out, err)
	})
	mux.HandleFunc("POST /boards/{boardID}/reviews/{reviewID}/submit", func(w http.ResponseWriter, r *http.Request) {
		var req submitReviewRequest
		if readJSON(w, r, &req) {
			writeJSON(w, nil, s.SubmitReview(r.Context(), r.PathValue("boardID"), req.AgentID, r.PathValue("reviewID"), req.Submission))
		}
	})
	mux.HandleFunc("POST /boards/{boardID}/reviews", func(w http.ResponseWriter, r *http.Request) {
		var req createReviewRequest
		if readJSON(w, r, &req) {
			out, err := s.CreateReview(r.Context(), r.PathValue("boardID"), req.AgentID, req.Input)
			writeJSON(w, out, err)
		}
	})

	// Rules
	mux.HandleFunc("GET /boards/{boardID}/rules", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.ListRules(r.PathValue("boardID"))
		writeJSON(w, out, err)
	})
	mux.HandleFunc("POST /boards/{boardID}/rules", func(w http.ResponseWriter, r *http.Request) {
		var rule TriggerRule
		if readJSON(w, r, &rule) {
			out, err := s.SaveRule(r.PathValue("boardID"), rule)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("PUT /boards/{boardID}/rules/{ruleID}/toggle", func(w http.ResponseWriter, r *http.Request) {
		var req toggleRuleRequest
		if readJSON(w, r, &req) {
			out, err := s.ToggleRule(r.PathValue("boardID"), r.PathValue("ruleID"), req.Enabled)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("DELETE /boards/{boardID}/rules/{ruleID}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, nil, s.DeleteRule(r.PathValue("boardID"), r.PathValue("ruleID")))
	})

	// Worktrees
	mux.HandleFunc("GET /boards/{boardID}/worktrees", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.ListWorktrees(r.PathValue("boardID"))
		writeJSON(w, out, err)
	})
	mux.HandleFunc("POST /boards/{boardID}/worktrees/{ticketKey}/cleanup", func(w http.ResponseWriter, r *http.Request) {
		var req cleanupWorktreeRequest
		if readJSON(w, r, &req) {
			out, err := s.CleanupWorktree(r.Context(), r.PathValue("boardID"), r.PathValue("ticketKey"), req.Force)
			writeJSON(w, out, err)
		}
	})

	// Accounts
	mux.HandleFunc("GET /accounts", func(w http.ResponseWriter, _ *http.Request) {
		out, err := s.ListAccounts()
		writeJSON(w, out, err)
	})
	mux.HandleFunc("POST /accounts", func(w http.ResponseWriter, r *http.Request) {
		var in accounts.AddInput
		if readJSON(w, r, &in) {
			out, err := s.AddAccount(r.Context(), in)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("PATCH /accounts/{accountID}", func(w http.ResponseWriter, r *http.Request) {
		var req renameAccountRequest
		if readJSON(w, r, &req) {
			out, err := s.RenameAccount(r.PathValue("accountID"), req.Name)
			writeJSON(w, out, err)
		}
	})
	mux.HandleFunc("DELETE /accounts/{accountID}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, nil, s.RemoveAccount(r.PathValue("accountID")))
	})

	return mux
}

// Client talks to a running node's board.Service over its Unix socket (ouro.sock).
type Client struct {
	http    *http.Client
	profile string
}

// NewHTTPClient returns a Client dialing the Unix domain socket at socketPath.
func NewHTTPClient(socketPath string) *Client {
	return NewHTTPClientWithProfile(socketPath, "")
}

// NewHTTPClientWithProfile returns a Client dialing socketPath and routing
// requests to profile via the Ouro-Profile header when profile is non-empty.
func NewHTTPClientWithProfile(socketPath, profile string) *Client {
	return &Client{
		profile: profile,
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socketPath)
				},
			},
		},
	}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://ouro"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.profile != "" {
		req.Header.Set(profileHeader, c.profile)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var ae apiError
		if err := json.NewDecoder(resp.Body).Decode(&ae); err != nil || ae.Error == "" {
			return fmt.Errorf("board api: unexpected HTTP %s", resp.Status)
		}
		for _, ec := range errorCodes {
			if ae.Code == ec.code {
				return fmt.Errorf("%w: %s", ec.target, ae.Error)
			}
		}
		return errors.New(ae.Error)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) ListBoards(ctx context.Context) ([]BoardConfig, error) {
	var out []BoardConfig
	err := c.do(ctx, http.MethodGet, "/boards", nil, &out)
	return out, err
}

func (c *Client) GetBoard(ctx context.Context, boardID string) (BoardView, error) {
	var out BoardView
	err := c.do(ctx, http.MethodGet, "/boards/"+url.PathEscape(boardID), nil, &out)
	return out, err
}

func (c *Client) SaveBoard(ctx context.Context, cfg BoardConfig) (BoardConfig, error) {
	var out BoardConfig
	err := c.do(ctx, http.MethodPost, "/boards", cfg, &out)
	return out, err
}

func (c *Client) DeleteBoard(ctx context.Context, boardID string) error {
	return c.do(ctx, http.MethodDelete, "/boards/"+url.PathEscape(boardID), nil, nil)
}

func (c *Client) SyncBoard(ctx context.Context, boardID string) (SyncResult, error) {
	var out SyncResult
	err := c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/sync", struct{}{}, &out)
	return out, err
}

func (c *Client) GetItem(ctx context.Context, boardID, itemID string) (Item, error) {
	var out Item
	err := c.do(ctx, http.MethodGet, "/boards/"+url.PathEscape(boardID)+"/items/"+url.PathEscape(itemID), nil, &out)
	return out, err
}

func (c *Client) CreateItem(ctx context.Context, boardID, agentID string, in CreateInput) (Item, error) {
	var out Item
	err := c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/items", createItemRequest{AgentID: agentID, Input: in}, &out)
	return out, err
}

func (c *Client) EditItem(ctx context.Context, boardID, agentID, itemID string, patch EditPatch) (Item, error) {
	var out Item
	err := c.do(ctx, http.MethodPatch, "/boards/"+url.PathEscape(boardID)+"/items/"+url.PathEscape(itemID), editItemRequest{AgentID: agentID, Patch: patch}, &out)
	return out, err
}

func (c *Client) MoveItem(ctx context.Context, boardID, agentID, itemID, laneID string) (Item, error) {
	var out Item
	err := c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/items/"+url.PathEscape(itemID)+"/move", moveItemRequest{AgentID: agentID, LaneID: laneID}, &out)
	return out, err
}

func (c *Client) CommentItem(ctx context.Context, boardID, agentID, itemID, body string) (ItemComment, error) {
	var out ItemComment
	err := c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/items/"+url.PathEscape(itemID)+"/comments", commentItemRequest{AgentID: agentID, Body: body}, &out)
	return out, err
}

func (c *Client) GetReviewDiff(ctx context.Context, boardID, agentID, reviewID string) (ReviewDiff, error) {
	var out ReviewDiff
	q := url.Values{}
	if agentID != "" {
		q.Set("agent_id", agentID)
	}
	path := "/boards/" + url.PathEscape(boardID) + "/reviews/" + url.PathEscape(reviewID) + "/diff"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) ListReviewComments(ctx context.Context, boardID, agentID, reviewID string) ([]ReviewComment, error) {
	var out []ReviewComment
	q := url.Values{}
	if agentID != "" {
		q.Set("agent_id", agentID)
	}
	path := "/boards/" + url.PathEscape(boardID) + "/reviews/" + url.PathEscape(reviewID) + "/comments"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) SubmitReview(ctx context.Context, boardID, agentID, reviewID string, in ReviewSubmission) error {
	return c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/reviews/"+url.PathEscape(reviewID)+"/submit", submitReviewRequest{AgentID: agentID, Submission: in}, nil)
}

func (c *Client) CreateReview(ctx context.Context, boardID, agentID string, in CreateReviewInput) (LinkedReview, error) {
	var out LinkedReview
	err := c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/reviews", createReviewRequest{AgentID: agentID, Input: in}, &out)
	return out, err
}

func (c *Client) ListRules(ctx context.Context, boardID string) ([]TriggerRule, error) {
	var out []TriggerRule
	err := c.do(ctx, http.MethodGet, "/boards/"+url.PathEscape(boardID)+"/rules", nil, &out)
	return out, err
}

func (c *Client) SaveRule(ctx context.Context, boardID string, rule TriggerRule) (TriggerRule, error) {
	var out TriggerRule
	err := c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/rules", rule, &out)
	return out, err
}

func (c *Client) ToggleRule(ctx context.Context, boardID, ruleID string, enabled bool) (TriggerRule, error) {
	var out TriggerRule
	err := c.do(ctx, http.MethodPut, "/boards/"+url.PathEscape(boardID)+"/rules/"+url.PathEscape(ruleID)+"/toggle", toggleRuleRequest{Enabled: enabled}, &out)
	return out, err
}

func (c *Client) DeleteRule(ctx context.Context, boardID, ruleID string) error {
	return c.do(ctx, http.MethodDelete, "/boards/"+url.PathEscape(boardID)+"/rules/"+url.PathEscape(ruleID), nil, nil)
}

func (c *Client) ListWorktrees(ctx context.Context, boardID string) ([]worktree.Entry, error) {
	var out []worktree.Entry
	err := c.do(ctx, http.MethodGet, "/boards/"+url.PathEscape(boardID)+"/worktrees", nil, &out)
	return out, err
}

func (c *Client) CleanupWorktree(ctx context.Context, boardID, ticketKey string, force bool) (worktree.CleanupResult, error) {
	var out worktree.CleanupResult
	err := c.do(ctx, http.MethodPost, "/boards/"+url.PathEscape(boardID)+"/worktrees/"+url.PathEscape(ticketKey)+"/cleanup", cleanupWorktreeRequest{Force: force}, &out)
	return out, err
}

func (c *Client) ListAccounts(ctx context.Context) ([]accounts.Account, error) {
	var out []accounts.Account
	err := c.do(ctx, http.MethodGet, "/accounts", nil, &out)
	return out, err
}

func (c *Client) AddAccount(ctx context.Context, in accounts.AddInput) (accounts.Account, error) {
	var out accounts.Account
	err := c.do(ctx, http.MethodPost, "/accounts", in, &out)
	return out, err
}

func (c *Client) RenameAccount(ctx context.Context, id, name string) (accounts.Account, error) {
	var out accounts.Account
	err := c.do(ctx, http.MethodPatch, "/accounts/"+url.PathEscape(id), renameAccountRequest{Name: name}, &out)
	return out, err
}

func (c *Client) RemoveAccount(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/accounts/"+url.PathEscape(id), nil, nil)
}
