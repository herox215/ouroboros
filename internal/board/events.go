package board

import (
	"slices"
	"strings"

	"ouroboros/internal/accounts"
	"ouroboros/internal/agents"
)

// MentionTarget identifies an agent resolved from an @mention in board text.
type MentionTarget struct {
	AgentID string
	Handle  string
}

// ExtractMentions extracts unique lowercase @handles from text while ignoring
// email addresses (such as foo@bar.com).
func ExtractMentions(text string) []string {
	var out []string
	seen := make(map[string]struct{})
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		if i > 0 && isEmailPrefixChar(text[i-1]) {
			continue
		}
		start := i + 1
		if start >= len(text) || !isHandleStart(text[start]) {
			continue
		}
		end := start + 1
		for end < len(text) && isHandleChar(text[end]) {
			end++
		}
		handle := strings.TrimRight(text[start:end], ".-")
		lower := strings.ToLower(handle)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, lower)
		i = end - 1
	}
	return out
}

func isEmailPrefixChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '_' || b == '.' || b == '-' || b == '+'
}

func isHandleStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isHandleChar(b byte) bool {
	return isHandleStart(b) || b == '_' || b == '-' || b == '.'
}

// IsSelfEvent reports whether ev was authored by actor (matching either remote
// UserID or handle), preventing self-trigger loops.
func IsSelfEvent(ev BoardEvent, actor Actor) bool {
	if ev.AuthorID != "" && actor.UserID != "" && ev.AuthorID == actor.UserID {
		return true
	}
	evAuthor := normalizeHandle(ev.Author)
	actorHandle := normalizeHandle(actor.Handle)
	return evAuthor != "" && actorHandle != "" && evAuthor == actorHandle
}

func normalizeHandle(raw string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
}

// MatchMentionedAgents resolves @mentions in text to non-reserved agents on cfg.
// For remote boards, agents match via their assigned platform accounts for the
// board's platform and normalized BaseURL. For local/markdown boards, agents
// match via their local handle (derived from their display name or profile name)
// and their agent ID.
func MatchMentionedAgents(text string, agentList []agents.Agent, accList []accounts.Account, cfg BoardConfig, profileName string) []MentionTarget {
	mentions := ExtractMentions(text)
	if len(mentions) == 0 {
		return nil
	}

	var normBase string
	if cfg.Source.IsRemote() {
		var err error
		normBase, err = accounts.NormalizeBaseURL(string(cfg.Source), cfg.BaseURL)
		if err != nil {
			return nil
		}
	}

	accByID := make(map[string]accounts.Account, len(accList))
	for _, a := range accList {
		accByID[a.ID] = a
	}

	// Build a map of lowercase handle -> agentID.
	handleToAgent := make(map[string]string)
	for _, ag := range agentList {
		if agents.Reserved(ag.ID) {
			continue
		}
		if cfg.Source.IsRemote() {
			for _, accID := range ag.Accounts {
				acc, ok := accByID[accID]
				h := normalizeHandle(acc.Username)
				if !ok || acc.Platform != string(cfg.Source) || acc.BaseURL != normBase || h == "" {
					continue
				}
				if _, exists := handleToAgent[h]; !exists {
					handleToAgent[h] = ag.ID
				}
			}
			continue
		}
		// Local or markdown board: match local handle and agent ID.
		display := ag.Name
		if display == "" && ag.ID == agents.Thread {
			display = profileName
		}
		if display == "" {
			display = ag.ID
		}
		for _, candidate := range []string{
			normalizeHandle(accounts.LocalHandle(display)),
			normalizeHandle(ag.ID),
		} {
			if candidate != "" {
				if _, exists := handleToAgent[candidate]; !exists {
					handleToAgent[candidate] = ag.ID
				}
			}
		}
	}

	var targets []MentionTarget
	var seenAgents []string
	for _, m := range mentions {
		agID, ok := handleToAgent[m]
		if !ok || slices.Contains(seenAgents, agID) {
			continue
		}
		seenAgents = append(seenAgents, agID)
		targets = append(targets, MentionTarget{
			AgentID: agID,
			Handle:  "@" + m,
		})
	}
	return targets
}
