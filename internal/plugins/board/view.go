package board

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	store "ouroboros/internal/board"
)

func short(id string) string { return id[:min(len(id), 8)] }

func clip(text string, max int) string {
	if len(text) <= max {
		return text
	}
	return strings.ToValidUTF8(text[:max], "") + " […]"
}

func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return clip(line, 300)
}

func ago(at, now time.Time) string {
	if at.IsZero() {
		return "never"
	}
	d := now.Sub(at)
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return strconv.Itoa(int(d/time.Minute)) + "m ago"
	}
	if d < 48*time.Hour {
		return strconv.Itoa(int(d/time.Hour)) + "h ago"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + "d ago"
}

func itemsInLane(items []store.Item, laneID string) []store.Item {
	var out []store.Item
	for _, it := range slices.Backward(items) {
		if it.LaneID == laneID {
			out = append(out, it)
		}
	}
	return out
}

func itemsInOrder(lanes []store.Lane, items []store.Item) []store.Item {
	var out []store.Item
	seen := make(map[string]struct{}, len(items))
	for _, l := range lanes {
		for _, it := range itemsInLane(items, l.ID) {
			out = append(out, it)
			seen[it.ID] = struct{}{}
		}
	}
	for _, it := range items {
		if _, ok := seen[it.ID]; !ok {
			out = append(out, it)
		}
	}
	return out
}

func itemLine(it store.Item, view store.BoardView, now time.Time) string {
	var b strings.Builder
	key := it.Key
	if key == "" {
		key = "#" + it.ID
	}
	fmt.Fprintf(&b, "%s %s", key, strconv.Quote(oneLine(it.Title)))
	if len(it.Reviews) > 0 {
		r := it.Reviews[0]
		fmt.Fprintf(&b, " · PR#%d (%s/%s)", r.Number, r.State, r.CheckState)
	}
	if wt, ok := view.Worktrees[it.ID]; ok {
		fmt.Fprintf(&b, " · wt:%s", wt.Branch)
		if wt.Protected {
			b.WriteString(" [protected]")
		}
		if wt.Orphaned {
			b.WriteString(" [orphaned]")
		}
	} else if note := itemWorktreeNote(view.Sessions, it.ID); note != "" {
		fmt.Fprintf(&b, " · %s", note)
	}
	for _, sess := range view.Sessions {
		if sess.ItemID == it.ID && sess.Active {
			fmt.Fprintf(&b, " · active:%s(%s)", sess.AgentID, short(sess.SessionID))
		}
	}
	if !it.Updated.IsZero() {
		b.WriteString(" · updated " + ago(it.Updated, now))
	}
	return b.String()
}

func boardOverview(view store.BoardView, now time.Time, markedID string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Board %q (%s, %s)", view.Config.Name, view.Config.ID, view.Config.Source)
	if !view.LastSync.IsZero() {
		fmt.Fprintf(&b, " · synced %s", ago(view.LastSync, now))
	}
	b.WriteString("\n")
	if len(view.Items) == 0 {
		b.WriteString("\nNo items on this board.")
		appendOrphanedWorktrees(&b, view)
		return strings.TrimRight(b.String(), "\n")
	}
	for _, lane := range view.Lanes {
		in := itemsInLane(view.Items, lane.ID)
		fmt.Fprintf(&b, "\n%s (%d)\n", strings.ToUpper(lane.Name), len(in))
		for _, it := range in {
			mark := "  "
			if it.ID == markedID {
				mark = "> "
			}
			b.WriteString(mark + itemLine(it, view, now) + "\n")
		}
	}
	appendOrphanedWorktrees(&b, view)
	return strings.TrimRight(b.String(), "\n")
}

func appendOrphanedWorktrees(b *strings.Builder, view store.BoardView) {
	orphans := orphanedWorktrees(view)
	if len(orphans) == 0 {
		return
	}
	fmt.Fprintf(b, "\nORPHANED WORKTREES (%d)\n", len(orphans))
	for _, wt := range orphans {
		fmt.Fprintf(b, "  #%s · wt:%s (%s)", wt.ItemID, wt.Branch, wt.Path)
		if wt.Protected {
			fmt.Fprintf(b, " [protected: %s]", wt.ProtectionReason)
		}
		b.WriteString("\n")
	}
}

func itemWorktreeNote(sessions map[string]store.AgentSession, itemID string) string {
	var best store.AgentSession
	for _, s := range sessions {
		if s.ItemID != itemID || s.WorktreeNote == "" {
			continue
		}
		if best.WorktreeNote == "" || s.LastActive.After(best.LastActive) {
			best = s
		}
	}
	return best.WorktreeNote
}

func orphanedWorktrees(view store.BoardView) []store.WorktreeState {
	known := make(map[string]bool, len(view.Items))
	for _, it := range view.Items {
		known[it.ID] = true
	}
	var out []store.WorktreeState
	for _, wt := range view.Worktrees {
		if wt.Orphaned || !known[wt.ItemID] {
			out = append(out, wt)
		}
	}
	slices.SortFunc(out, func(a, b store.WorktreeState) int {
		return strings.Compare(a.ItemID, b.ItemID)
	})
	return out
}

func itemDetail(it store.Item, view store.BoardView, now time.Time) string {
	var b strings.Builder
	key := it.Key
	if key == "" {
		key = "#" + it.ID
	}
	fmt.Fprintf(&b, "Item %s: %s\nLane: %s", key, oneLine(it.Title), it.LaneID)
	if it.Author != "" {
		fmt.Fprintf(&b, "\nAuthor: %s", it.Author)
	}
	if len(it.Labels) > 0 {
		fmt.Fprintf(&b, "\nLabels: %s", strings.Join(it.Labels, ", "))
	}
	if it.URL != "" {
		fmt.Fprintf(&b, "\nURL: %s", it.URL)
	}
	if wt, ok := view.Worktrees[it.ID]; ok {
		fmt.Fprintf(&b, "\nWorktree: %s (branch %s)", wt.Path, wt.Branch)
		if wt.Protected {
			fmt.Fprintf(&b, " [protected: %s]", wt.ProtectionReason)
		}
		if wt.Orphaned {
			b.WriteString(" [orphaned]")
		}
	} else if note := itemWorktreeNote(view.Sessions, it.ID); note != "" {
		fmt.Fprintf(&b, "\nWorktree: %s", note)
	}
	if !it.Created.IsZero() || !it.Updated.IsZero() {
		fmt.Fprintf(&b, "\nCreated %s, updated %s.", ago(it.Created, now), ago(it.Updated, now))
	}
	if strings.TrimSpace(it.Body) != "" {
		b.WriteString("\n\n" + it.Body)
	}
	if len(it.Reviews) > 0 {
		b.WriteString("\n\nLinked Reviews:")
		for _, r := range it.Reviews {
			fmt.Fprintf(&b, "\n- [%s] #%d %s (%s, checks: %s, %s -> %s)", r.ID, r.Number, oneLine(r.Title), r.State, r.CheckState, r.HeadBranch, r.BaseBranch)
		}
	}
	if len(it.Comments) > 0 {
		b.WriteString("\n\nComments:")
		for _, c := range it.Comments {
			fmt.Fprintf(&b, "\n- %s, %s: %s", ago(c.Created, now), c.Author, c.Body)
		}
	}
	return b.String()
}
