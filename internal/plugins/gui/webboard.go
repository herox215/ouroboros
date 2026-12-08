package gui

import (
	"encoding/json"
	"net/http"

	"ouroboros/internal/accounts"
	store "ouroboros/internal/board"
)

func (w *webFront) readBoardJSON(rw http.ResponseWriter, r *http.Request, dst any) bool {
	if !w.sameOrigin(rw, r) {
		return false
	}
	r.Body = http.MaxBytesReader(rw, r.Body, 128<<10)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		http.Error(rw, "the request cannot be read: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func (w *webFront) boards(rw http.ResponseWriter, r *http.Request) {
	list, err := w.profile.boardList(r.Context())
	answer(rw, list, err)
}

func (w *webFront) board(rw http.ResponseWriter, r *http.Request) {
	view, err := w.profile.boardView(r.Context(), r.URL.Query().Get("id"))
	answer(rw, view, err)
}

func (w *webFront) ticket(rw http.ResponseWriter, r *http.Request) {
	boardID := r.URL.Query().Get("board")
	itemID := r.URL.Query().Get("id")
	if boardID == "" || itemID == "" {
		http.Error(rw, "board and id are required", http.StatusBadRequest)
		return
	}
	item, err := w.profile.boardTicket(r.Context(), boardID, itemID)
	answer(rw, item, err)
}

func (w *webFront) saveBoard(rw http.ResponseWriter, r *http.Request) {
	var cfg store.BoardConfig
	if !w.readBoardJSON(rw, r, &cfg) {
		return
	}
	saved, err := w.profile.saveBoard(r.Context(), cfg)
	answer(rw, saved, err)
}

func (w *webFront) deleteBoard(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	answer(rw, struct{}{}, w.profile.deleteBoard(r.Context(), body.ID))
}

func (w *webFront) syncBoard(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	res, err := w.profile.syncBoard(r.Context(), body.ID)
	answer(rw, res, err)
}

func (w *webFront) boardRules(rw http.ResponseWriter, r *http.Request) {
	rules, err := w.profile.boardRules(r.Context(), r.URL.Query().Get("board"))
	answer(rw, rules, err)
}

func (w *webFront) saveBoardRule(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		Board string            `json:"board"`
		Rule  store.TriggerRule `json:"rule"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	saved, err := w.profile.saveBoardRule(r.Context(), body.Board, body.Rule)
	answer(rw, saved, err)
}

func (w *webFront) toggleBoardRule(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		Board   string `json:"board"`
		Rule    string `json:"rule"`
		Enabled bool   `json:"enabled"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	updated, err := w.profile.toggleBoardRule(r.Context(), body.Board, body.Rule, body.Enabled)
	answer(rw, updated, err)
}

func (w *webFront) deleteBoardRule(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		Board string `json:"board"`
		Rule  string `json:"rule"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	answer(rw, struct{}{}, w.profile.deleteBoardRule(r.Context(), body.Board, body.Rule))
}

func (w *webFront) accountsList(rw http.ResponseWriter, r *http.Request) {
	list, err := w.profile.accountList(r.Context())
	answer(rw, list, err)
}

func (w *webFront) addAccount(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Platform string `json:"platform"`
		BaseURL  string `json:"base_url"`
		Token    string `json:"token"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	acc, err := w.profile.addAccount(r.Context(), accounts.AddInput{
		Name:     body.Name,
		Platform: body.Platform,
		BaseURL:  body.BaseURL,
		Token:    body.Token,
	})
	answer(rw, acc, err)
}

func (w *webFront) renameAccount(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	acc, err := w.profile.renameAccount(r.Context(), body.ID, body.Name)
	answer(rw, acc, err)
}

func (w *webFront) removeAccount(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !w.readBoardJSON(rw, r, &body) {
		return
	}
	answer(rw, struct{}{}, w.profile.removeAccount(r.Context(), body.ID))
}
