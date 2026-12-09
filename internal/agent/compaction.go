package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"ouroboros/internal/chat"
)

// CompactionProvider is the name of the built-in LLM compaction ContextProvider.
const CompactionProvider = "compaction"

const (
	defaultCompactionTimeout = 30 * time.Second
	compactionSummaryHeader  = "[Compacted conversation summary — earlier turns were summarized to stay within the context window]\n\n"
	compactionSystemPrompt   = "You compact earlier conversation turns into a concise, structured summary so an assistant can continue seamlessly without losing context.\n" +
		"Write in clear markdown with these exact sections:\n" +
		"## Goal\n" +
		"## Completed Steps\n" +
		"## Relevant Files & Commands\n" +
		"## Decisions\n" +
		"## Open Items\n\n" +
		"Rules:\n" +
		"- Preserve exact file paths, symbol names, commands, config keys, and error messages.\n" +
		"- Merge with any prior summary instead of repeating it.\n" +
		"- Never include raw secrets, tokens, passwords, or private keys; keep [redacted] placeholders.\n" +
		"- Be concise and factual."
	redactedSecret = "[redacted]"
)

var errEmptyCompaction = errors.New("compaction model returned an empty summary")

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{12,}`),
	regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9_]{16,}|glpat-[A-Za-z0-9_-]{16,}|AIza[A-Za-z0-9_-]{20,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})\b`),
}

// CompactionStatus reports the compaction state of a conversation.
type CompactionStatus struct {
	Active       bool      `json:"active,omitempty"`
	Compactions  int       `json:"compactions,omitempty"`
	Fallbacks    int       `json:"fallbacks,omitempty"`
	SummaryBytes int       `json:"summary_bytes,omitempty"`
	SavedBytes   int       `json:"saved_bytes,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	LastAt       time.Time `json:"last_at,omitzero"`
}

// CompactorOptions configures a built-in LLM compaction ContextProvider.
type CompactorOptions struct {
	// Secrets returns known secret values (such as API keys or tokens) that
	// must be redacted before calling the compaction model or storing a
	// summary. May be nil.
	Secrets func() []string
	// Timeout bounds each compaction LLM call; defaults to 30s.
	Timeout time.Duration
}

// Compactor implements the built-in "compaction" ContextProvider. When a
// conversation exceeds the active model's history budget, it compacts older
// turns above a stable user-message suffix into a structured LLM summary.
// On compaction failure or timeout, it falls back to safe trimming and emits
// a Diagnostic instead of aborting the conversation.
type Compactor struct {
	secrets func() []string
	timeout time.Duration
	now     func() time.Time

	mu            sync.Mutex
	clock         uint64
	conversations map[string]*compactedConv
}

type compactedConv struct {
	seeded   bool
	summary  string
	msgs     []chat.Message
	lastUsed uint64
	status   CompactionStatus
}

// NewCompactor returns a new built-in compaction ContextProvider controller.
func NewCompactor(opts CompactorOptions) *Compactor {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultCompactionTimeout
	}
	return &Compactor{
		secrets:       opts.Secrets,
		timeout:       timeout,
		now:           time.Now,
		conversations: map[string]*compactedConv{},
	}
}

// Provider returns the ContextProvider backed by c.
func (c *Compactor) Provider() ContextProvider {
	return ContextProvider{
		Name:    CompactionProvider,
		Observe: c.observe,
		Prepare: c.prepare,
	}
}

// Status returns the compaction status of the conversation contextID.
func (c *Compactor) Status(contextID string) CompactionStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.conversations[contextID]; ok {
		return conv.status
	}
	return CompactionStatus{}
}

// Forget removes all compaction state for contextID.
func (c *Compactor) Forget(contextID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.conversations, contextID)
}

func (c *Compactor) convLocked(id string) *compactedConv {
	c.clock++
	conv := c.conversations[id]
	if conv == nil {
		conv = &compactedConv{}
		c.conversations[id] = conv
	}
	conv.lastUsed = c.clock
	conv.status.Active = true
	if len(c.conversations) > maxContexts {
		var oldest string
		for k, v := range c.conversations {
			if oldest == "" || v.lastUsed < c.conversations[oldest].lastUsed {
				oldest = k
			}
		}
		delete(c.conversations, oldest)
	}
	return conv
}

func (c *Compactor) observe(_ context.Context, proc Processing, msg chat.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	conv := c.convLocked(proc.Conversation.ID)
	if conv.seeded {
		conv.msgs = lastImages(append(conv.msgs, copyMessages([]chat.Message{msg})[0]))
	}
	return nil
}

func (c *Compactor) prepare(ctx context.Context, prep Preparation) ([]chat.Message, error) {
	system := prep.Messages[0]
	source, ephemeral := splitEphemeral(prep.Messages[1:])
	id := prep.Conversation.ID

	c.mu.Lock()
	conv := c.convLocked(id)
	if !conv.seeded {
		conv.msgs = lastImages(copyMessages(source))
		conv.seeded = true
	}
	conv.msgs = repairToolPairs(conv.msgs)
	summary := conv.summary
	msgs := copyMessages(conv.msgs)
	c.mu.Unlock()

	budgets := prep.Budgets.normalize()
	effective := withSummary(summary, msgs)
	size := sizes(effective)
	if len(effective) <= budgets.MaxHistory && size[0] <= budgets.MaxHistoryBytes {
		return assemblePrepared(system, prep.Context, summary, msgs, ephemeral), nil
	}

	bare := thoughtless(msgs)
	less := sizes(bare)
	splitAt := cut(bare, less, max(1, budgets.KeptHistory-1), budgets.KeptHistoryBytes)
	if splitAt == 0 || (less[splitAt] > size[0]/2 && len(effective)-splitAt > len(effective)/2 && size[0] <= budgets.HugeHistoryBytes) {
		return assemblePrepared(system, prep.Context, summary, msgs, ephemeral), nil
	}

	older, suffix := bare[:splitAt], bare[splitAt:]
	newSummary, err := c.summarize(ctx, prep, summary, older)
	if err != nil {
		ReportDiagnostic(ctx, Diagnostic{Plugin: CompactionProvider, Phase: "compact", Err: err})
		c.mu.Lock()
		if cur, ok := c.conversations[id]; ok {
			cur.summary = ""
			cur.msgs = lastImages(copyMessages(suffix))
			cur.status.Fallbacks++
			cur.status.SummaryBytes = 0
			cur.status.LastError = err.Error()
			cur.status.LastAt = c.now()
		}
		c.mu.Unlock()
		return assemblePrepared(system, prep.Context, "", suffix, ephemeral), nil
	}

	afterSize := sizes(withSummary(newSummary, suffix))[0]
	saved := max(0, size[0]-afterSize)
	c.mu.Lock()
	if cur, ok := c.conversations[id]; ok {
		cur.summary = newSummary
		cur.msgs = lastImages(copyMessages(suffix))
		cur.status.Compactions++
		cur.status.SummaryBytes = len(newSummary)
		cur.status.SavedBytes = saved
		cur.status.LastError = ""
		cur.status.LastAt = c.now()
	}
	c.mu.Unlock()
	return assemblePrepared(system, prep.Context, newSummary, suffix, ephemeral), nil
}

func (c *Compactor) summarize(ctx context.Context, prep Preparation, priorSummary string, older []chat.Message) (string, error) {
	var known []string
	if c.secrets != nil {
		known = c.secrets()
	}
	transcript := formatForCompaction(priorSummary, older, known)
	compactCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := prep.Model.Complete(compactCtx, prep.ModelName, []chat.Message{
		{Role: "system", Content: compactionSystemPrompt},
		{Role: "user", Content: transcript},
	}, nil)
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(redactSecrets(resp.Content, known))
	if text == "" {
		return "", errEmptyCompaction
	}
	return text, nil
}

func formatForCompaction(priorSummary string, older []chat.Message, secrets []string) string {
	var b strings.Builder
	if priorSummary != "" {
		b.WriteString("Previous summary:\n")
		b.WriteString(redactSecrets(priorSummary, secrets))
		b.WriteString("\n\n")
	}
	b.WriteString("Earlier turns to compact:\n")
	for _, m := range older {
		fmt.Fprintf(&b, "\n[%s]", m.Role)
		if m.ToolCallID != "" {
			fmt.Fprintf(&b, " (tool_call_id=%s)", m.ToolCallID)
		}
		b.WriteByte('\n')
		if m.Content != "" {
			b.WriteString(redactSecrets(m.Content, secrets))
			b.WriteByte('\n')
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "tool_call %s(%s)\n", tc.Function.Name, redactSecrets(tc.Function.Arguments, secrets))
		}
	}
	return b.String()
}

func redactSecrets(s string, known []string) string {
	if s == "" {
		return s
	}
	var filtered []string
	for _, secret := range known {
		if secret != "" {
			filtered = append(filtered, secret)
		}
	}
	slices.SortFunc(filtered, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, secret := range filtered {
		s = strings.ReplaceAll(s, secret, redactedSecret)
	}
	for _, re := range secretPatterns {
		s = re.ReplaceAllString(s, redactedSecret)
	}
	return s
}

func splitEphemeral(msgs []chat.Message) ([]chat.Message, *chat.Message) {
	if len(msgs) == 0 {
		return nil, nil
	}
	last := msgs[len(msgs)-1]
	if last.Role == "user" && (strings.HasPrefix(last.Content, "[Not from the user:") || last.Content == emptyNote) {
		return msgs[:len(msgs)-1], &last
	}
	return msgs, nil
}

func repairToolPairs(msgs []chat.Message) []chat.Message {
	var out []chat.Message
	var pending []string
	for _, m := range msgs {
		if len(pending) > 0 && m.Role != "tool" {
			for _, id := range pending {
				out = append(out, chat.Message{Role: "tool", ToolCallID: id, Content: "[This call did not finish.]"})
			}
			pending = nil
		}
		if m.Role == "tool" {
			if !slices.Contains(pending, m.ToolCallID) {
				continue
			}
			pending = slices.DeleteFunc(pending, func(id string) bool { return id == m.ToolCallID })
		}
		for _, tc := range m.ToolCalls {
			pending = append(pending, tc.ID)
		}
		out = append(out, m)
	}
	return out
}

func withSummary(summary string, msgs []chat.Message) []chat.Message {
	if summary == "" {
		return msgs
	}
	out := make([]chat.Message, 0, len(msgs)+1)
	out = append(out, chat.Message{Role: "user", Content: compactionSummaryHeader + summary})
	return append(out, msgs...)
}

func assemblePrepared(system chat.Message, hookCtx []chat.Message, summary string, msgs []chat.Message, ephemeral *chat.Message) []chat.Message {
	out := make([]chat.Message, 0, 1+len(hookCtx)+1+len(msgs)+1)
	out = append(out, system)
	out = append(out, hookCtx...)
	out = append(out, withSummary(summary, msgs)...)
	if ephemeral != nil {
		out = append(out, *ephemeral)
	}
	return out
}
