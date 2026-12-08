package gui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"ouroboros/internal/accounts"
	store "ouroboros/internal/board"
	"ouroboros/internal/home"
	"ouroboros/plugin"
)

// boardTimeout bounds synchronous board/account API calls made by the GUI.
const boardTimeout = 30 * time.Second

// errNoBoards is returned when no board service or socket is configured.
var errNoBoards = errors.New("board service is not available")

// boardAPI is the Single-Source-of-Truth node interface for multi-board
// configuration, sync, trigger rules, and forge platform accounts. Both
// *board.Client (over ouro.sock) and serviceBoardAPI (in-process *board.Service)
// implement it without duplicating validation or reading board files directly.
type boardAPI interface {
	ListBoards(ctx context.Context) ([]store.BoardConfig, error)
	GetBoard(ctx context.Context, boardID string) (store.BoardView, error)
	SaveBoard(ctx context.Context, cfg store.BoardConfig) (store.BoardConfig, error)
	DeleteBoard(ctx context.Context, boardID string) error
	SyncBoard(ctx context.Context, boardID string) (store.SyncResult, error)
	GetItem(ctx context.Context, boardID, itemID string) (store.Item, error)
	ListRules(ctx context.Context, boardID string) ([]store.TriggerRule, error)
	SaveRule(ctx context.Context, boardID string, rule store.TriggerRule) (store.TriggerRule, error)
	ToggleRule(ctx context.Context, boardID, ruleID string, enabled bool) (store.TriggerRule, error)
	DeleteRule(ctx context.Context, boardID, ruleID string) error
	ListAccounts(ctx context.Context) ([]accounts.Account, error)
	AddAccount(ctx context.Context, in accounts.AddInput) (accounts.Account, error)
	RenameAccount(ctx context.Context, id, name string) (accounts.Account, error)
	RemoveAccount(ctx context.Context, id string) error
}

// serviceBoardAPI adapts an in-process *board.Service to boardAPI.
type serviceBoardAPI struct {
	svc *store.Service
}

func (a serviceBoardAPI) ListBoards(_ context.Context) ([]store.BoardConfig, error) {
	return a.svc.ListBoards()
}

func (a serviceBoardAPI) GetBoard(_ context.Context, boardID string) (store.BoardView, error) {
	return a.svc.GetBoard(boardID)
}

func (a serviceBoardAPI) SaveBoard(_ context.Context, cfg store.BoardConfig) (store.BoardConfig, error) {
	return a.svc.SaveBoard(cfg)
}

func (a serviceBoardAPI) DeleteBoard(_ context.Context, boardID string) error {
	return a.svc.DeleteBoard(boardID)
}

func (a serviceBoardAPI) SyncBoard(ctx context.Context, boardID string) (store.SyncResult, error) {
	return a.svc.SyncBoard(ctx, boardID)
}

func (a serviceBoardAPI) GetItem(_ context.Context, boardID, itemID string) (store.Item, error) {
	return a.svc.GetItem(boardID, itemID)
}

func (a serviceBoardAPI) ListRules(_ context.Context, boardID string) ([]store.TriggerRule, error) {
	return a.svc.ListRules(boardID)
}

func (a serviceBoardAPI) SaveRule(_ context.Context, boardID string, rule store.TriggerRule) (store.TriggerRule, error) {
	return a.svc.SaveRule(boardID, rule)
}

func (a serviceBoardAPI) ToggleRule(_ context.Context, boardID, ruleID string, enabled bool) (store.TriggerRule, error) {
	return a.svc.ToggleRule(boardID, ruleID, enabled)
}

func (a serviceBoardAPI) DeleteRule(_ context.Context, boardID, ruleID string) error {
	return a.svc.DeleteRule(boardID, ruleID)
}

func (a serviceBoardAPI) ListAccounts(_ context.Context) ([]accounts.Account, error) {
	return a.svc.ListAccounts()
}

func (a serviceBoardAPI) AddAccount(ctx context.Context, in accounts.AddInput) (accounts.Account, error) {
	return a.svc.AddAccount(ctx, in)
}

func (a serviceBoardAPI) RenameAccount(_ context.Context, id, name string) (accounts.Account, error) {
	return a.svc.RenameAccount(id, name)
}

func (a serviceBoardAPI) RemoveAccount(_ context.Context, id string) error {
	return a.svc.RemoveAccount(id)
}

// resolveBoardAPI prefers the in-process *board.Service when running inside
// ouro serve, falling back to an HTTP client over ouro.sock for a standalone
// desktop GUI process.
func resolveBoardAPI(ctx *plugin.Context, dir home.Dir) boardAPI {
	if ctx != nil {
		if all := plugin.All[*store.Service](ctx); len(all) > 0 && all[0] != nil {
			return serviceBoardAPI{svc: all[0]}
		}
	}
	if dir == "" {
		return nil
	}
	var profileID string
	if dir.Root() != dir {
		profileID = filepath.Base(string(dir))
	}
	return store.NewHTTPClientWithProfile(dir.Socket(), profileID)
}

// BoardSummary describes one configured board for multi-board navigation.
type BoardSummary struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Source store.Source      `json:"source"`
	Active int               `json:"active"`
	Total  int               `json:"total"`
	Config store.BoardConfig `json:"config"`
}

func (p *profile) boardClient() (boardAPI, error) {
	if p.boards == nil {
		return nil, errNoBoards
	}
	api := p.boards()
	if api == nil {
		return nil, errNoBoards
	}
	return api, nil
}

// Boards lists all configured boards with active/total item counts.
func (w *Window) Boards() ([]BoardSummary, error) { return w.profile.boardList(w.ctx) }

// Board returns the dynamic lanes, items, active sessions, worktrees, and
// config for board id (or the first configured board when id is empty).
func (w *Window) Board(id string) (store.BoardView, error) { return w.profile.boardView(w.ctx, id) }

// Ticket returns one board item in full, including body, comments, and reviews.
func (w *Window) Ticket(boardID, itemID string) (store.Item, error) {
	return w.profile.boardTicket(w.ctx, boardID, itemID)
}

// SaveBoard creates or updates a board configuration via the node's service.
func (w *Window) SaveBoard(cfg store.BoardConfig) (store.BoardConfig, error) {
	return w.profile.saveBoard(w.ctx, cfg)
}

// DeleteBoard removes a configured board via the node's service.
func (w *Window) DeleteBoard(id string) error { return w.profile.deleteBoard(w.ctx, id) }

// SyncBoard triggers an incremental sync for board id via the node's service.
func (w *Window) SyncBoard(id string) (store.SyncResult, error) {
	return w.profile.syncBoard(w.ctx, id)
}

// BoardRules lists all configured trigger rules for boardID.
func (w *Window) BoardRules(boardID string) ([]store.TriggerRule, error) {
	return w.profile.boardRules(w.ctx, boardID)
}

// SaveBoardRule inserts or updates a trigger rule on boardID.
func (w *Window) SaveBoardRule(boardID string, rule store.TriggerRule) (store.TriggerRule, error) {
	return w.profile.saveBoardRule(w.ctx, boardID, rule)
}

// ToggleBoardRule enables or disables ruleID on boardID.
func (w *Window) ToggleBoardRule(boardID, ruleID string, enabled bool) (store.TriggerRule, error) {
	return w.profile.toggleBoardRule(w.ctx, boardID, ruleID, enabled)
}

// DeleteBoardRule deletes ruleID from boardID.
func (w *Window) DeleteBoardRule(boardID, ruleID string) error {
	return w.profile.deleteBoardRule(w.ctx, boardID, ruleID)
}

// Accounts lists all verified forge platform accounts.
func (w *Window) Accounts() ([]accounts.Account, error) { return w.profile.accountList(w.ctx) }

// AddAccount verifies and stores a new forge platform account.
func (w *Window) AddAccount(in accounts.AddInput) (accounts.Account, error) {
	return w.profile.addAccount(w.ctx, in)
}

// RenameAccount renames an existing forge platform account.
func (w *Window) RenameAccount(id, name string) (accounts.Account, error) {
	return w.profile.renameAccount(w.ctx, id, name)
}

// RemoveAccount removes a forge platform account and strips it from all agents.
func (w *Window) RemoveAccount(id string) error { return w.profile.removeAccount(w.ctx, id) }

func withBoardTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, boardTimeout)
}

func countActive(view store.BoardView) (active, total int) {
	terminal := make(map[string]bool, len(view.Lanes))
	for _, lane := range view.Lanes {
		if lane.Terminal {
			terminal[lane.ID] = true
		}
	}
	total = len(view.Items)
	for _, it := range view.Items {
		if !terminal[it.LaneID] {
			active++
		}
	}
	return active, total
}

func (p *profile) boardList(parent context.Context) ([]BoardSummary, error) {
	api, err := p.boardClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	cfgs, err := api.ListBoards(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]BoardSummary, 0, len(cfgs))
	for _, cfg := range cfgs {
		sum := BoardSummary{
			ID:     cfg.ID,
			Name:   cfg.Name,
			Source: cfg.Source,
			Config: cfg,
		}
		if view, err := api.GetBoard(ctx, cfg.ID); err == nil {
			sum.Active, sum.Total = countActive(view)
		}
		out = append(out, sum)
	}
	return out, nil
}

func (p *profile) boardView(parent context.Context, id string) (store.BoardView, error) {
	api, err := p.boardClient()
	if err != nil {
		return store.BoardView{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	id = strings.TrimSpace(id)
	if id == "" {
		cfgs, err := api.ListBoards(ctx)
		if err != nil {
			return store.BoardView{}, err
		}
		if len(cfgs) == 0 {
			return store.BoardView{Lanes: []store.Lane{}, Items: []store.Item{}}, nil
		}
		id = cfgs[0].ID
	}
	view, err := api.GetBoard(ctx, id)
	if err != nil {
		return store.BoardView{}, err
	}
	if view.Lanes == nil {
		view.Lanes = []store.Lane{}
	}
	if view.Items == nil {
		view.Items = []store.Item{}
	}
	return view, nil
}

func (p *profile) boardTicket(parent context.Context, boardID, itemID string) (store.Item, error) {
	api, err := p.boardClient()
	if err != nil {
		return store.Item{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.GetItem(ctx, strings.TrimSpace(boardID), strings.TrimSpace(itemID))
}

func (p *profile) saveBoard(parent context.Context, cfg store.BoardConfig) (store.BoardConfig, error) {
	api, err := p.boardClient()
	if err != nil {
		return store.BoardConfig{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.SaveBoard(ctx, cfg)
}

func (p *profile) deleteBoard(parent context.Context, id string) error {
	api, err := p.boardClient()
	if err != nil {
		return err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.DeleteBoard(ctx, strings.TrimSpace(id))
}

func (p *profile) syncBoard(parent context.Context, id string) (store.SyncResult, error) {
	api, err := p.boardClient()
	if err != nil {
		return store.SyncResult{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.SyncBoard(ctx, strings.TrimSpace(id))
}

func (p *profile) boardRules(parent context.Context, boardID string) ([]store.TriggerRule, error) {
	api, err := p.boardClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	rules, err := api.ListRules(ctx, strings.TrimSpace(boardID))
	if err != nil {
		return nil, err
	}
	if rules == nil {
		return []store.TriggerRule{}, nil
	}
	return rules, nil
}

func (p *profile) saveBoardRule(parent context.Context, boardID string, rule store.TriggerRule) (store.TriggerRule, error) {
	api, err := p.boardClient()
	if err != nil {
		return store.TriggerRule{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.SaveRule(ctx, strings.TrimSpace(boardID), rule)
}

func (p *profile) toggleBoardRule(parent context.Context, boardID, ruleID string, enabled bool) (store.TriggerRule, error) {
	api, err := p.boardClient()
	if err != nil {
		return store.TriggerRule{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.ToggleRule(ctx, strings.TrimSpace(boardID), strings.TrimSpace(ruleID), enabled)
}

func (p *profile) deleteBoardRule(parent context.Context, boardID, ruleID string) error {
	api, err := p.boardClient()
	if err != nil {
		return err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.DeleteRule(ctx, strings.TrimSpace(boardID), strings.TrimSpace(ruleID))
}

func (p *profile) accountList(parent context.Context) ([]accounts.Account, error) {
	api, err := p.boardClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	list, err := api.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	if list == nil {
		return []accounts.Account{}, nil
	}
	return list, nil
}

func (p *profile) addAccount(parent context.Context, in accounts.AddInput) (accounts.Account, error) {
	api, err := p.boardClient()
	if err != nil {
		return accounts.Account{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.AddAccount(ctx, in)
}

func (p *profile) renameAccount(parent context.Context, id, name string) (accounts.Account, error) {
	api, err := p.boardClient()
	if err != nil {
		return accounts.Account{}, err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.RenameAccount(ctx, strings.TrimSpace(id), name)
}

func (p *profile) removeAccount(parent context.Context, id string) error {
	api, err := p.boardClient()
	if err != nil {
		return err
	}
	ctx, cancel := withBoardTimeout(parent)
	defer cancel()
	return api.RemoveAccount(ctx, strings.TrimSpace(id))
}
