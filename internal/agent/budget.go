package agent

import "context"

// Budgets holds the history and tool-result limits derived from the active
// model's context window.
type Budgets struct {
	// ContextTokens is the active model's context window in tokens, or 0 when
	// unknown (in which case the default byte/message limits apply).
	ContextTokens int
	// MaxHistory and MaxHistoryBytes are the thresholds above which older
	// messages are trimmed or compacted.
	MaxHistory      int
	MaxHistoryBytes int
	// KeptHistory and KeptHistoryBytes are the target size of the suffix kept
	// after trimming or compaction.
	KeptHistory      int
	KeptHistoryBytes int
	// HugeHistoryBytes is the hard upper bound above which trimming/compaction
	// runs even if it removes less than half of the conversation.
	HugeHistoryBytes int
	// ToolBudget is how many bytes of tool results an answer may accumulate
	// before the LLM is warned on subsequent rounds.
	ToolBudget int
}

const (
	bytesPerToken       = 4
	minMaxHistoryBytes  = 64 << 10
	maxMaxHistoryBytes  = 2 << 20
	minKeptHistoryBytes = 32 << 10
	maxKeptHistoryBytes = 1 << 20
	minHugeHistoryBytes = 256 << 10
	maxHugeHistoryBytes = 4 << 20
	minToolBudget       = 32 << 10
	maxToolBudget       = 512 << 10
	minMaxHistory       = 24
	maxMaxHistory       = 320
)

func defaultBudgets() Budgets {
	return Budgets{
		MaxHistory:       maxHistory,
		MaxHistoryBytes:  maxHistoryBytes,
		KeptHistory:      keptHistory,
		KeptHistoryBytes: keptHistoryBytes,
		HugeHistoryBytes: hugeHistoryBytes,
		ToolBudget:       Budget,
	}
}

// BudgetsForContext derives history and tool-result budgets from contextTokens
// (the model's context window in tokens). When contextTokens <= 0, the default
// budgets are returned.
func BudgetsForContext(contextTokens int) Budgets {
	if contextTokens <= 0 {
		return defaultBudgets()
	}
	windowBytes := contextTokens * bytesPerToken
	maxBytes := clampInt(windowBytes/2, minMaxHistoryBytes, maxMaxHistoryBytes)
	keptBytes := clampInt(maxBytes/2, minKeptHistoryBytes, maxKeptHistoryBytes)
	hugeBytes := clampInt(maxBytes*4, minHugeHistoryBytes, maxHugeHistoryBytes)
	toolBudget := clampInt(windowBytes/4, minToolBudget, maxToolBudget)
	maxMsgs := clampInt(maxBytes*maxHistory/maxHistoryBytes, minMaxHistory, maxMaxHistory)
	return Budgets{
		ContextTokens:    contextTokens,
		MaxHistory:       maxMsgs,
		MaxHistoryBytes:  maxBytes,
		KeptHistory:      maxMsgs / 2,
		KeptHistoryBytes: keptBytes,
		HugeHistoryBytes: hugeBytes,
		ToolBudget:       toolBudget,
	}
}

func (b Budgets) normalize() Budgets {
	if b.MaxHistory <= 0 || b.MaxHistoryBytes <= 0 {
		return defaultBudgets()
	}
	return b
}

func clampInt(v, lo, hi int) int {
	return min(max(v, lo), hi)
}

type budgetKey struct{}

// ContextBudget returns the tool-result byte budget of the answer that ctx
// belongs to, or Budget outside of an answer.
func ContextBudget(ctx context.Context) int {
	if b, ok := ctx.Value(budgetKey{}).(int); ok && b > 0 {
		return b
	}
	return Budget
}
