package board

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"ouroboros/internal/agents"
	"ouroboros/internal/assistant"
	store "ouroboros/internal/board"
	"ouroboros/plugin"
)

// Tool names exposed by the Multi-Board v2 plugin.
const (
	ToolBoardList       = "board_list"
	ToolBoardRead       = assistant.ToolBoardRead
	ToolTicketCreate    = assistant.ToolTicketCreate
	ToolTicketEdit      = "ticket_edit"
	ToolTicketMove      = "ticket_move"
	ToolTicketComment   = assistant.ToolTicketComment
	ToolReviewRead      = "review_read"
	ToolReviewSubmit    = "review_submit"
	ToolReviewCreate    = "review_create"
	ToolBoardRun        = "board_run"
	ToolBoardRuleList   = "board_rule_list"
	ToolBoardRuleSave   = "board_rule_save"
	ToolBoardRuleToggle = "board_rule_toggle"
	ToolBoardRuleDelete = "board_rule_delete"
)

func makeTool[T any](name, description, schema string, run func(ctx context.Context, args T) (string, error)) plugin.Tool {
	return plugin.Tool{
		Name:        name,
		Description: description,
		Schema:      schema,
		OwnerOnly:   true,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var args T
			if err := plugin.Decode(name, raw, &args); err != nil {
				return "", err
			}
			return run(ctx, args)
		},
	}
}

type (
	boardReadArgs struct {
		Board     string `json:"board"`
		Lane      string `json:"lane"`
		HasReview bool   `json:"has_review"`
		Ticket    string `json:"ticket"`
	}
	ticketCreateArgs struct {
		Board  string   `json:"board"`
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Lane   string   `json:"lane"`
		Labels []string `json:"labels"`
	}
	ticketEditArgs struct {
		Board  string    `json:"board"`
		Ticket string    `json:"ticket"`
		Title  *string   `json:"title"`
		Body   *string   `json:"body"`
		Labels *[]string `json:"labels"`
	}
	ticketMoveArgs struct {
		Board  string `json:"board"`
		Ticket string `json:"ticket"`
		Lane   string `json:"lane"`
	}
	ticketCommentArgs struct {
		Board  string `json:"board"`
		Ticket string `json:"ticket"`
		Body   string `json:"body"`
	}
	reviewReadArgs struct {
		Board  string `json:"board"`
		Review string `json:"review"`
	}
	reviewSubmitArgs struct {
		Board     string                `json:"board"`
		Review    string                `json:"review"`
		Action    store.ReviewAction    `json:"action"`
		Body      string                `json:"body"`
		CommitSHA string                `json:"commit_sha"`
		Comments  []store.InlineComment `json:"comments"`
	}
	reviewCreateArgs struct {
		Board      string `json:"board"`
		Ticket     string `json:"ticket"`
		Title      string `json:"title"`
		Body       string `json:"body"`
		HeadBranch string `json:"head_branch"`
		BaseBranch string `json:"base_branch"`
		Draft      bool   `json:"draft"`
	}
	boardRunArgs struct {
		Board  string `json:"board"`
		Ticket string `json:"ticket"`
		Agent  string `json:"agent"`
		Prompt string `json:"prompt"`
	}
	ruleListArgs struct {
		Board string `json:"board"`
	}
	ruleSaveArgs struct {
		Board   string          `json:"board"`
		ID      string          `json:"id"`
		Name    string          `json:"name"`
		Enabled bool            `json:"enabled"`
		Event   store.EventKind `json:"event"`
		Lane    string          `json:"lane"`
		Agent   string          `json:"agent"`
		Prompt  string          `json:"prompt"`
	}
	ruleToggleArgs struct {
		Board   string `json:"board"`
		RuleID  string `json:"rule_id"`
		Enabled bool   `json:"enabled"`
	}
	ruleDeleteArgs struct {
		Board  string `json:"board"`
		RuleID string `json:"rule_id"`
	}
)

func (b *engine) resolveBoardID(requested string, createLocalIfEmpty bool) (string, error) {
	if id := strings.TrimSpace(requested); id != "" {
		return id, nil
	}
	boards, err := b.svc.ListBoards()
	if err != nil {
		return "", err
	}
	for _, cfg := range boards {
		if cfg.ID == "local" {
			return cfg.ID, nil
		}
	}
	if len(boards) > 0 {
		return boards[0].ID, nil
	}
	if !createLocalIfEmpty {
		return "", store.ErrBoardNotFound
	}
	cfg, err := b.svc.SaveBoard(store.BoardConfig{
		ID:             "local",
		Name:           "Local Board",
		Source:         store.SourceLocal,
		ListenMentions: true,
	})
	if err != nil {
		return "", err
	}
	return cfg.ID, nil
}

func (b *engine) formatBoardRead(a boardReadArgs) (string, error) {
	boardID, err := b.resolveBoardID(a.Board, false)
	if err != nil {
		return "", err
	}
	view, err := b.svc.GetBoard(boardID)
	if err != nil {
		return "", err
	}
	if id := strings.TrimSpace(a.Ticket); id != "" {
		it, err := b.svc.GetItem(boardID, id)
		if err != nil {
			return "", err
		}
		return itemDetail(it, view, b.now()), nil
	}
	if lane := strings.TrimSpace(a.Lane); lane != "" || a.HasReview {
		var filtered []store.Item
		for _, it := range view.Items {
			if lane != "" && !strings.EqualFold(it.LaneID, lane) {
				continue
			}
			if a.HasReview && len(it.Reviews) == 0 {
				continue
			}
			filtered = append(filtered, it)
		}
		view.Items = filtered
	}
	return boardOverview(view, b.now(), ""), nil
}

func (b *engine) formatReviewRead(ctx context.Context, boardID, agentID, reviewID string) (string, error) {
	diff, err := b.svc.GetReviewDiff(ctx, boardID, agentID, reviewID)
	if err != nil {
		return "", err
	}
	cmts, err := b.svc.ListReviewComments(ctx, boardID, agentID, reviewID)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Review %s (base: %s, head: %s)\n", diff.ReviewID, diff.BaseSHA, diff.HeadSHA)
	if len(diff.Files) > 0 {
		out.WriteString("\nFiles:\n")
		for _, f := range diff.Files {
			fmt.Fprintf(&out, "- %s (%s)\n", f.Path, f.Status)
		}
	}
	if strings.TrimSpace(diff.Patch) != "" {
		fmt.Fprintf(&out, "\nDiff:\n%s\n", clip(diff.Patch, 12000))
	}
	if len(cmts) > 0 {
		out.WriteString("\nReview Comments:\n")
		for _, c := range cmts {
			loc := ""
			if c.Path != "" {
				loc = fmt.Sprintf(" [%s:%d]", c.Path, c.Line)
			}
			fmt.Fprintf(&out, "- %s%s: %s\n", c.Author, loc, c.Body)
		}
	}
	return strings.TrimSpace(out.String()), nil
}

// threadTools returns the owner-only chat tools contributed for the main thread.
func (b *engine) threadTools() []plugin.Tool {
	tools := []plugin.Tool{
		makeTool(ToolBoardList, "List all configured boards with their source, repo/path, and trigger rule count.",
			`{"type":"object","properties":{},"required":[]}`,
			func(_ context.Context, _ struct{}) (string, error) {
				boards, err := b.svc.ListBoards()
				if err != nil {
					return "", err
				}
				if len(boards) == 0 {
					return "No boards configured.", nil
				}
				var out strings.Builder
				for _, cfg := range boards {
					loc := cfg.Path
					if cfg.Repo != "" {
						loc = cfg.Repo
					}
					fmt.Fprintf(&out, "- %s (%s, %s", cfg.ID, cfg.Name, cfg.Source)
					if loc != "" {
						fmt.Fprintf(&out, ", %s", loc)
					}
					fmt.Fprintf(&out, ", mentions=%v, rules=%d)\n", cfg.ListenMentions, len(cfg.Rules))
				}
				return strings.TrimRight(out.String(), "\n"), nil
			}),
		makeTool(ToolBoardRead, "Read a board's lanes and items, filter by lane or linked PR/MR, or inspect a single ticket in full.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string","description":"board ID (defaults to local/first board)"},`+
				`"lane":{"type":"string","description":"filter items by lane ID"},`+
				`"has_review":{"type":"boolean","description":"only include items with linked PRs/MRs"},`+
				`"ticket":{"type":"string","description":"ticket ID or key to read in full"}`+
				`},"required":[]}`,
			func(_ context.Context, a boardReadArgs) (string, error) {
				return b.formatBoardRead(a)
			}),
		makeTool(ToolTicketCreate, "Create a new ticket on a board.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string","description":"board ID (defaults to local)"},`+
				`"title":{"type":"string","description":"ticket title"},`+
				`"body":{"type":"string","description":"ticket description"},`+
				`"lane":{"type":"string","description":"initial lane ID"},`+
				`"labels":{"type":"array","items":{"type":"string"}}`+
				`},"required":["title"]}`,
			func(ctx context.Context, a ticketCreateArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, true)
				if err != nil {
					return "", err
				}
				it, err := b.svc.CreateItem(ctx, boardID, agents.Thread, store.CreateInput{
					Title:  a.Title,
					Body:   a.Body,
					LaneID: a.Lane,
					Labels: a.Labels,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Created %s (%q) in lane %s on board %s.", it.Key, it.Title, it.LaneID, boardID), nil
			}),
		makeTool(ToolTicketEdit, "Edit a ticket's title, body, or labels.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"ticket":{"type":"string"},`+
				`"title":{"type":"string"},`+
				`"body":{"type":"string"},`+
				`"labels":{"type":"array","items":{"type":"string"}}`+
				`},"required":["ticket"]}`,
			func(ctx context.Context, a ticketEditArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				it, err := b.svc.EditItem(ctx, boardID, agents.Thread, a.Ticket, store.EditPatch{
					Title:  a.Title,
					Body:   a.Body,
					Labels: a.Labels,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Updated %s (%q) on board %s.", it.Key, it.Title, boardID), nil
			}),
		makeTool(ToolTicketMove, "Move a ticket to another lane.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"ticket":{"type":"string"},`+
				`"lane":{"type":"string"}`+
				`},"required":["ticket","lane"]}`,
			func(ctx context.Context, a ticketMoveArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				it, err := b.svc.MoveItem(ctx, boardID, agents.Thread, a.Ticket, a.Lane)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Moved %s to lane %s on board %s.", it.Key, it.LaneID, boardID), nil
			}),
		makeTool(ToolTicketComment, "Post a comment on a ticket.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"ticket":{"type":"string"},`+
				`"body":{"type":"string"}`+
				`},"required":["ticket","body"]}`,
			func(ctx context.Context, a ticketCommentArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				cmt, err := b.svc.CommentItem(ctx, boardID, agents.Thread, a.Ticket, a.Body)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Posted comment %s on %s/%s.", cmt.ID, boardID, a.Ticket), nil
			}),
		makeTool(ToolReviewRead, "Read a PR/MR diff and review comments on a remote board.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"review":{"type":"string"}`+
				`},"required":["board","review"]}`,
			func(ctx context.Context, a reviewReadArgs) (string, error) {
				return b.formatReviewRead(ctx, a.Board, agents.Thread, a.Review)
			}),
		makeTool(ToolReviewSubmit, "Submit a code review (comment, approve, or request_changes) on a PR/MR.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"review":{"type":"string"},`+
				`"action":{"type":"string","enum":["comment","approve","request_changes"]},`+
				`"body":{"type":"string"},`+
				`"commit_sha":{"type":"string"},`+
				`"comments":{"type":"array","items":{"type":"object"}}`+
				`},"required":["board","review","action"]}`,
			func(ctx context.Context, a reviewSubmitArgs) (string, error) {
				err := b.svc.SubmitReview(ctx, a.Board, agents.Thread, a.Review, store.ReviewSubmission{
					Action:    a.Action,
					Body:      a.Body,
					CommitSHA: a.CommitSHA,
					Comments:  a.Comments,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Submitted %s review on %s/%s.", a.Action, a.Board, a.Review), nil
			}),
		makeTool(ToolReviewCreate, "Open a new PR/MR linked to a ticket on a remote board.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"ticket":{"type":"string"},`+
				`"title":{"type":"string"},`+
				`"body":{"type":"string"},`+
				`"head_branch":{"type":"string"},`+
				`"base_branch":{"type":"string"},`+
				`"draft":{"type":"boolean"}`+
				`},"required":["board","title","head_branch","base_branch"]}`,
			func(ctx context.Context, a reviewCreateArgs) (string, error) {
				rev, err := b.svc.CreateReview(ctx, a.Board, agents.Thread, store.CreateReviewInput{
					ItemID:     a.Ticket,
					Title:      a.Title,
					Body:       a.Body,
					HeadBranch: a.HeadBranch,
					BaseBranch: a.BaseBranch,
					Draft:      a.Draft,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Opened review %s (%s -> %s) on board %s.", rev.ID, rev.HeadBranch, rev.BaseBranch, a.Board), nil
			}),
		makeTool(ToolBoardRun, "Start or continue an isolated work session for a chosen agent on a board ticket/PR.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"ticket":{"type":"string"},`+
				`"agent":{"type":"string"},`+
				`"prompt":{"type":"string"}`+
				`},"required":["ticket","prompt"]}`,
			func(ctx context.Context, a boardRunArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				view, err := b.svc.GetBoard(boardID)
				if err != nil {
					return "", err
				}
				item, err := b.svc.GetItem(boardID, a.Ticket)
				if err != nil {
					return "", err
				}
				agentID := agents.Of(strings.TrimSpace(a.Agent))
				sid, reused, err := b.runOrContinueSession(ctx, view.Config, item, agentID, a.Prompt)
				if err != nil {
					return "", err
				}
				if reused {
					return fmt.Sprintf("Continued warm session %s for %s as %s.", short(sid), item.Key, agentID), nil
				}
				return fmt.Sprintf("Started session %s for %s as %s.", short(sid), item.Key, agentID), nil
			}),
		makeTool(ToolBoardRuleList, "List trigger rules configured on a board.",
			`{"type":"object","properties":{"board":{"type":"string"}},"required":[]}`,
			func(_ context.Context, a ruleListArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				rules, err := b.svc.ListRules(boardID)
				if err != nil {
					return "", err
				}
				if len(rules) == 0 {
					return fmt.Sprintf("No trigger rules on board %s.", boardID), nil
				}
				var out strings.Builder
				for _, r := range rules {
					fmt.Fprintf(&out, "- %s (%s): enabled=%v event=%s lane=%q agent=%s\n", r.ID, r.Name, r.Enabled, r.Event, r.LaneID, r.AgentID)
				}
				return strings.TrimRight(out.String(), "\n"), nil
			}),
		makeTool(ToolBoardRuleSave, "Create or update a trigger rule on a board.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"id":{"type":"string"},`+
				`"name":{"type":"string"},`+
				`"enabled":{"type":"boolean"},`+
				`"event":{"type":"string","enum":["lane_enter","item_created","review_updated","comment"]},`+
				`"lane":{"type":"string"},`+
				`"agent":{"type":"string"},`+
				`"prompt":{"type":"string"}`+
				`},"required":["id","event","agent","prompt"]}`,
			func(_ context.Context, a ruleSaveArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				saved, err := b.svc.SaveRule(boardID, store.TriggerRule{
					ID:      a.ID,
					Name:    a.Name,
					Enabled: a.Enabled,
					Event:   a.Event,
					LaneID:  a.Lane,
					AgentID: a.Agent,
					Prompt:  a.Prompt,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Saved rule %s on board %s (enabled=%v).", saved.ID, boardID, saved.Enabled), nil
			}),
		makeTool(ToolBoardRuleToggle, "Enable or disable a trigger rule on a board.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"rule_id":{"type":"string"},`+
				`"enabled":{"type":"boolean"}`+
				`},"required":["rule_id","enabled"]}`,
			func(_ context.Context, a ruleToggleArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				r, err := b.svc.ToggleRule(boardID, a.RuleID, a.Enabled)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Rule %s on board %s enabled=%v.", r.ID, boardID, r.Enabled), nil
			}),
		makeTool(ToolBoardRuleDelete, "Delete a trigger rule from a board.",
			`{"type":"object","properties":{`+
				`"board":{"type":"string"},`+
				`"rule_id":{"type":"string"}`+
				`},"required":["rule_id"]}`,
			func(_ context.Context, a ruleDeleteArgs) (string, error) {
				boardID, err := b.resolveBoardID(a.Board, false)
				if err != nil {
					return "", err
				}
				if err := b.svc.DeleteRule(boardID, a.RuleID); err != nil {
					return "", err
				}
				return fmt.Sprintf("Deleted rule %s from board %s.", a.RuleID, boardID), nil
			}),
	}
	for i := range tools {
		tools[i].ThreadOnly = true
	}
	return tools
}

// workerTools returns board tools bound to (boardID, agentID) for a work
// session so every write passes through accounts.Store.Authorize for agentID.
func (b *engine) workerTools(boardID, agentID string) []plugin.Tool {
	return []plugin.Tool{
		makeTool(ToolBoardRead, "Read the current board or a specific ticket in full.",
			`{"type":"object","properties":{`+
				`"lane":{"type":"string"},`+
				`"has_review":{"type":"boolean"},`+
				`"ticket":{"type":"string"}`+
				`},"required":[]}`,
			func(_ context.Context, a boardReadArgs) (string, error) {
				a.Board = boardID
				return b.formatBoardRead(a)
			}),
		makeTool(ToolTicketEdit, "Edit a ticket on this board.",
			`{"type":"object","properties":{`+
				`"ticket":{"type":"string"},`+
				`"title":{"type":"string"},`+
				`"body":{"type":"string"},`+
				`"labels":{"type":"array","items":{"type":"string"}}`+
				`},"required":["ticket"]}`,
			func(ctx context.Context, a ticketEditArgs) (string, error) {
				it, err := b.svc.EditItem(ctx, boardID, agentID, a.Ticket, store.EditPatch{
					Title:  a.Title,
					Body:   a.Body,
					Labels: a.Labels,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Updated %s (%q).", it.Key, it.Title), nil
			}),
		makeTool(ToolTicketMove, "Move a ticket to another lane on this board.",
			`{"type":"object","properties":{`+
				`"ticket":{"type":"string"},`+
				`"lane":{"type":"string"}`+
				`},"required":["ticket","lane"]}`,
			func(ctx context.Context, a ticketMoveArgs) (string, error) {
				it, err := b.svc.MoveItem(ctx, boardID, agentID, a.Ticket, a.Lane)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Moved %s to lane %s.", it.Key, it.LaneID), nil
			}),
		makeTool(ToolTicketComment, "Post a comment on a ticket on this board.",
			`{"type":"object","properties":{`+
				`"ticket":{"type":"string"},`+
				`"body":{"type":"string"}`+
				`},"required":["ticket","body"]}`,
			func(ctx context.Context, a ticketCommentArgs) (string, error) {
				cmt, err := b.svc.CommentItem(ctx, boardID, agentID, a.Ticket, a.Body)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Posted comment %s on %s.", cmt.ID, a.Ticket), nil
			}),
		makeTool(ToolReviewRead, "Read a PR/MR diff and review comments on this board.",
			`{"type":"object","properties":{"review":{"type":"string"}},"required":["review"]}`,
			func(ctx context.Context, a reviewReadArgs) (string, error) {
				return b.formatReviewRead(ctx, boardID, agentID, a.Review)
			}),
		makeTool(ToolReviewSubmit, "Submit a review on a PR/MR on this board.",
			`{"type":"object","properties":{`+
				`"review":{"type":"string"},`+
				`"action":{"type":"string","enum":["comment","approve","request_changes"]},`+
				`"body":{"type":"string"},`+
				`"commit_sha":{"type":"string"},`+
				`"comments":{"type":"array","items":{"type":"object"}}`+
				`},"required":["review","action"]}`,
			func(ctx context.Context, a reviewSubmitArgs) (string, error) {
				if err := b.svc.SubmitReview(ctx, boardID, agentID, a.Review, store.ReviewSubmission{
					Action:    a.Action,
					Body:      a.Body,
					CommitSHA: a.CommitSHA,
					Comments:  a.Comments,
				}); err != nil {
					return "", err
				}
				return fmt.Sprintf("Submitted %s review on %s.", a.Action, a.Review), nil
			}),
		makeTool(ToolReviewCreate, "Open a new PR/MR linked to a ticket on this board.",
			`{"type":"object","properties":{`+
				`"ticket":{"type":"string"},`+
				`"title":{"type":"string"},`+
				`"body":{"type":"string"},`+
				`"head_branch":{"type":"string"},`+
				`"base_branch":{"type":"string"},`+
				`"draft":{"type":"boolean"}`+
				`},"required":["title","head_branch","base_branch"]}`,
			func(ctx context.Context, a reviewCreateArgs) (string, error) {
				rev, err := b.svc.CreateReview(ctx, boardID, agentID, store.CreateReviewInput{
					ItemID:     a.Ticket,
					Title:      a.Title,
					Body:       a.Body,
					HeadBranch: a.HeadBranch,
					BaseBranch: a.BaseBranch,
					Draft:      a.Draft,
				})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Opened review %s (%s -> %s).", rev.ID, rev.HeadBranch, rev.BaseBranch), nil
			}),
	}
}
