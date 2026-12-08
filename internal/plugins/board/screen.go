package board

import (
	"context"
	"fmt"

	store "ouroboros/internal/board"
	"ouroboros/plugin"
)

// screen is /board in the terminal UI: multi-board view with dynamic lanes,
// linked reviews, active worktrees/sessions, and full detail of the selected item.
func (b *engine) screen() plugin.Screen {
	stepTicket := func(by int64) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			b.selectedItem.Add(by)
			view, ok, err := b.selectedBoardView()
			if err != nil || !ok || len(view.Items) == 0 {
				return "", err
			}
			it := b.chosenItem(view)
			return fmt.Sprintf("%s %s", it.Key, oneLine(it.Title)), nil
		}
	}
	nextBoard := func(context.Context) (string, error) {
		b.selectedBoard.Add(1)
		b.selectedItem.Store(0)
		view, ok, err := b.selectedBoardView()
		if err != nil || !ok {
			return "", err
		}
		return fmt.Sprintf("board %s", view.Config.Name), nil
	}
	syncNow := func(ctx context.Context) (string, error) {
		view, ok, err := b.selectedBoardView()
		if err != nil || !ok {
			return "", err
		}
		if _, err := b.svc.SyncBoard(ctx, view.Config.ID); err != nil {
			return "", err
		}
		return fmt.Sprintf("synced %s", view.Config.Name), nil
	}

	return plugin.Screen{
		Command: "board",
		Title:   "Boards",
		Body: func(context.Context) (string, error) {
			view, ok, err := b.selectedBoardView()
			if err != nil {
				return "", err
			}
			if !ok {
				return "No boards configured yet. Add a board or create a ticket to get started.", nil
			}
			return b.renderScreen(view), nil
		},
		Actions: []plugin.Action{
			{Name: "next board", Run: nextBoard},
			{Name: "next ticket", Run: stepTicket(1)},
			{Name: "previous ticket", Run: stepTicket(-1)},
			{Name: "sync now", Run: syncNow},
		},
	}
}

func (b *engine) selectedBoardView() (store.BoardView, bool, error) {
	boards, err := b.svc.ListBoards()
	if err != nil {
		return store.BoardView{}, false, err
	}
	if len(boards) == 0 {
		return store.BoardView{}, false, nil
	}
	n := int64(len(boards))
	idx := ((b.selectedBoard.Load() % n) + n) % n
	view, err := b.svc.GetBoard(boards[idx].ID)
	if err != nil {
		return store.BoardView{}, false, err
	}
	return view, true, nil
}

func (b *engine) chosenItem(view store.BoardView) store.Item {
	listed := itemsInOrder(view.Lanes, view.Items)
	n := int64(len(listed))
	return listed[((b.selectedItem.Load()%n)+n)%n]
}

func (b *engine) renderScreen(view store.BoardView) string {
	now := b.now()
	if len(view.Items) == 0 {
		return boardOverview(view, now, "")
	}
	chosen := b.chosenItem(view)
	return boardOverview(view, now, chosen.ID) + "\n\n" + itemDetail(chosen, view, now)
}
