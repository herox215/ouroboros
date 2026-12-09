package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/chat"
)

func TestBudgetsForContextScaling(t *testing.T) {
	def := BudgetsForContext(0)
	if def.ContextTokens != 0 || def.MaxHistory != maxHistory || def.MaxHistoryBytes != maxHistoryBytes ||
		def.KeptHistory != keptHistory || def.KeptHistoryBytes != keptHistoryBytes ||
		def.HugeHistoryBytes != hugeHistoryBytes || def.ToolBudget != Budget {
		t.Fatalf("default budgets = %+v", def)
	}
	if neg := BudgetsForContext(-100); neg != def {
		t.Fatalf("negative context budgets = %+v, want %+v", neg, def)
	}
	if norm := (Budgets{}).normalize(); norm != def {
		t.Fatalf("zero normalize = %+v, want %+v", norm, def)
	}

	small := BudgetsForContext(32_000)
	medium := BudgetsForContext(128_000)
	large := BudgetsForContext(512_000)
	huge := BudgetsForContext(2_000_000)

	if !(small.MaxHistoryBytes < medium.MaxHistoryBytes && medium.MaxHistoryBytes < large.MaxHistoryBytes) {
		t.Fatalf("max history bytes did not scale: small=%d medium=%d large=%d",
			small.MaxHistoryBytes, medium.MaxHistoryBytes, large.MaxHistoryBytes)
	}
	if !(small.ToolBudget < medium.ToolBudget && medium.ToolBudget < large.ToolBudget) {
		t.Fatalf("tool budget did not scale: small=%d medium=%d large=%d",
			small.ToolBudget, medium.ToolBudget, large.ToolBudget)
	}
	if !(small.MaxHistory < medium.MaxHistory && medium.MaxHistory < large.MaxHistory) {
		t.Fatalf("max history msgs did not scale: small=%d medium=%d large=%d",
			small.MaxHistory, medium.MaxHistory, large.MaxHistory)
	}
	if small.MaxHistoryBytes != minMaxHistoryBytes || small.ToolBudget != minToolBudget {
		t.Fatalf("small budgets = %+v", small)
	}
	if huge.MaxHistoryBytes != maxMaxHistoryBytes || huge.ToolBudget != maxToolBudget || huge.MaxHistory != maxMaxHistory {
		t.Fatalf("huge budgets not clamped: %+v", huge)
	}
}

func TestAgentWithContextWindowAndContextBudget(t *testing.T) {
	if got := ContextBudget(context.Background()); got != Budget {
		t.Fatalf("outside answer ContextBudget = %d, want %d", got, Budget)
	}
	var seenBudget int
	tool := NewTool("check", "check", nil, func(ctx context.Context, _ struct{}) (string, error) {
		seenBudget = ContextBudget(ctx)
		return strings.Repeat("x", 40_000), nil
	})
	var secondCallMsgs []chat.Message
	calls := 0
	llm := llmFunc(func(msgs []chat.Message) chat.Message {
		calls++
		if calls == 1 {
			return chat.Message{ToolCalls: []chat.ToolCall{{ID: "1", Function: chat.FunctionCall{Name: "check", Arguments: "{}"}}}}
		}
		secondCallMsgs = msgs
		return chat.Message{Content: "done"}
	})
	a := New(llm, "small-model", "sys", tool).WithContextWindow(32_000)
	if a.Budgets().ContextTokens != 32_000 {
		t.Fatalf("Budgets = %+v", a.Budgets())
	}
	// WithTools preserves context window budgets.
	a = a.WithTools(tool)
	if a.Budgets().ToolBudget != minToolBudget {
		t.Fatalf("WithTools lost budgets: %+v", a.Budgets())
	}
	if _, err := a.Respond(context.Background(), "c1", "go"); err != nil {
		t.Fatal(err)
	}
	if seenBudget != minToolBudget {
		t.Fatalf("seen ContextBudget = %d, want %d", seenBudget, minToolBudget)
	}
	// 40_000 bytes > 32 KiB tool budget for 32K model, so the gathered note must appear.
	last := secondCallMsgs[len(secondCallMsgs)-1]
	if !strings.Contains(last.Content, "results of tools of this answer") {
		t.Fatalf("expected tool budget note for 32K model, got %q", last.Content)
	}
	// ReportDiagnostic outside an answer is a no-op.
	ReportDiagnostic(context.Background(), Diagnostic{Plugin: "x", Phase: "y", Err: errors.New("ignored")})
}

type compactTestLLM struct {
	mu           sync.Mutex
	compactCalls int
	compactInput []string
	compactReply string
	compactErr   error
	compactDelay time.Duration
	mainCalls    [][]chat.Message
	toolOnTurn   int
	turn         int
}

func (m *compactTestLLM) Complete(ctx context.Context, _ string, msgs []chat.Message, tools []chat.Tool) (chat.Message, error) {
	m.mu.Lock()
	isCompact := len(tools) == 0 && len(msgs) > 0 && msgs[0].Content == compactionSystemPrompt
	if isCompact {
		m.compactCalls++
		m.compactInput = append(m.compactInput, msgs[1].Content)
		delay := m.compactDelay
		reply := m.compactReply
		err := m.compactErr
		m.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return chat.Message{}, ctx.Err()
			}
		}
		if err != nil {
			return chat.Message{}, err
		}
		return chat.Message{Content: reply}, nil
	}
	m.turn++
	turn := m.turn
	toolOn := m.toolOnTurn
	m.mainCalls = append(m.mainCalls, copyMessages(msgs))
	m.mu.Unlock()
	if toolOn > 0 && turn == toolOn {
		return chat.Message{ToolCalls: []chat.ToolCall{{ID: fmt.Sprintf("call-%d", turn), Function: chat.FunctionCall{Name: "echo", Arguments: `{"v":"sk-supersecretvalue1234567890"}`}}}}, nil
	}
	return chat.Message{Content: fmt.Sprintf("reply-%d", turn)}, nil
}

func TestCompactionStepBasedCacheFriendlyAndSecrets(t *testing.T) {
	knownSecret := "MY_TOP_SECRET_TOKEN_XYZ"
	comp := NewCompactor(CompactorOptions{
		Secrets: func() []string { return []string{"", knownSecret, "short"} },
	})
	llm := &compactTestLLM{
		compactReply: "## Goal\nFinish task without " + knownSecret + " or sk-leakedsecret123456789012\n## Completed Steps\n- checked",
		toolOnTurn:   2,
	}
	tool := NewTool("echo", "echo", nil, func(_ context.Context, _ struct{ V string }) (string, error) {
		return "tool output with " + knownSecret + " and Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig and -----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----", nil
	})
	a, err := New(llm, "small", "sys", tool).WithContextWindow(32_000).WithExtensions(CompactionProvider, []ContextProvider{comp.Provider()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st := comp.Status("c1"); st.Active {
		t.Fatalf("unexpected active status before first call: %+v", st)
	}

	// Send enough turns to cross the 32K model's MaxHistory (24 messages) and trigger compaction.
	for i := range 14 {
		msg := fmt.Sprintf("turn-%d %s %s", i, knownSecret, strings.Repeat("a", 500))
		if _, err := a.Respond(context.Background(), "c1", msg); err != nil {
			t.Fatalf("turn %d failed: %v", i, err)
		}
	}

	st := comp.Status("c1")
	if !st.Active || st.Compactions < 1 || st.SummaryBytes == 0 || st.LastError != "" || st.LastAt.IsZero() {
		t.Fatalf("unexpected compaction status: %+v", st)
	}
	if llm.compactCalls != 1 {
		t.Fatalf("expected 1 step-based compaction, got %d", llm.compactCalls)
	}
	// Verify secrets were redacted before sending to compaction LLM.
	in := llm.compactInput[0]
	for _, secret := range []string{knownSecret, "sk-supersecretvalue1234567890", "eyJhbGciOiJIUzI1NiJ9", "BEGIN RSA PRIVATE KEY"} {
		if strings.Contains(in, secret) {
			t.Fatalf("secret %q leaked into compaction prompt: %s", secret, in)
		}
	}
	if !strings.Contains(in, redactedSecret) {
		t.Fatalf("expected %q placeholder in compaction prompt", redactedSecret)
	}

	// Next turn stays below threshold: must NOT trigger compaction again, and summary prefix stays identical.
	lastSummaryBefore := llm.mainCalls[len(llm.mainCalls)-1][1].Content
	if strings.Contains(lastSummaryBefore, knownSecret) || strings.Contains(lastSummaryBefore, "sk-leakedsecret123456789012") {
		t.Fatalf("secret leaked into stored summary: %s", lastSummaryBefore)
	}
	if _, err := a.Respond(context.Background(), "c1", "follow-up"); err != nil {
		t.Fatal(err)
	}
	if llm.compactCalls != 1 {
		t.Fatalf("compaction fired again on next turn (not cache-friendly): %d", llm.compactCalls)
	}
	lastSummaryAfter := llm.mainCalls[len(llm.mainCalls)-1][1].Content
	if lastSummaryAfter != lastSummaryBefore {
		t.Fatalf("summary prefix changed between compactions (broke prompt cache)")
	}

	// Push past threshold a second time to verify prior summary is merged.
	for i := range 12 {
		if _, err := a.Respond(context.Background(), "c1", fmt.Sprintf("more-%d %s", i, strings.Repeat("b", 500))); err != nil {
			t.Fatal(err)
		}
	}
	if llm.compactCalls < 2 {
		t.Fatalf("expected second compaction, got %d", llm.compactCalls)
	}
	if !strings.Contains(llm.compactInput[1], "Previous summary:") {
		t.Fatalf("second compaction did not include prior summary: %s", llm.compactInput[1])
	}

	comp.Forget("c1")
	if st := comp.Status("c1"); st.Active {
		t.Fatalf("status remained after Forget: %+v", st)
	}
}

func TestCompactionFailSafeFallbackAndDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		reply   string
		delay   time.Duration
		timeout time.Duration
	}{
		{"provider_error", errors.New("provider unavailable"), "", 0, time.Second},
		{"empty_summary", nil, "   ", 0, time.Second},
		{"timeout", nil, "late", 100 * time.Millisecond, 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comp := NewCompactor(CompactorOptions{Timeout: tc.timeout})
			llm := &compactTestLLM{compactErr: tc.err, compactReply: tc.reply, compactDelay: tc.delay}
			a, err := New(llm, "small", "sys").WithContextWindow(32_000).WithExtensions(CompactionProvider, []ContextProvider{comp.Provider()}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var diags []Diagnostic
			for i := range 14 {
				_, err := a.Run(context.Background(), "c1", fmt.Sprintf("msg-%d %s", i, strings.Repeat("z", 500)), Observer{
					Diagnostic: func(d Diagnostic) { diags = append(diags, d) },
				})
				if err != nil {
					t.Fatalf("conversation aborted on compaction failure at turn %d: %v", i, err)
				}
			}
			st := comp.Status("c1")
			if st.Fallbacks < 1 || st.LastError == "" {
				t.Fatalf("expected fallback status, got %+v", st)
			}
			if len(diags) == 0 || diags[0].Plugin != CompactionProvider || diags[0].Phase != "compact" {
				t.Fatalf("expected compaction diagnostic, got %+v", diags)
			}
		})
	}
}

func TestCompactionEdgeCases(t *testing.T) {
	// splitEphemeral cases.
	if msgs, eph := splitEphemeral(nil); msgs != nil || eph != nil {
		t.Fatalf("splitEphemeral(nil) = %v, %v", msgs, eph)
	}
	base := []chat.Message{{Role: "user", Content: "hi"}, {Role: "user", Content: emptyNote}}
	if msgs, eph := splitEphemeral(base); len(msgs) != 1 || eph == nil || eph.Content != emptyNote {
		t.Fatalf("splitEphemeral(emptyNote) = %v, %v", msgs, eph)
	}
	// redactSecrets empty string.
	if got := redactSecrets("", []string{"abc"}); got != "" {
		t.Fatalf("redactSecrets empty = %q", got)
	}
	// repairToolPairs closes dangling tool calls and drops orphan tool results.
	broken := []chat.Message{
		{Role: "tool", ToolCallID: "orphan", Content: "drop"},
		{Role: "user", Content: "u1"},
		{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: "c1"}}},
		{Role: "user", Content: "u2"},
	}
	repaired := repairToolPairs(broken)
	if err := validatePrepared(chat.Message{Role: "system"}, append([]chat.Message{{Role: "system"}}, repaired...)); err != nil {
		t.Fatalf("repaired invalid: %v (%+v)", err, repaired)
	}

	// Hysteresis deferral (single huge user message -> splitAt == 0, no compaction call).
	comp := NewCompactor(CompactorOptions{})
	llm := &compactTestLLM{compactReply: "summary"}
	p := comp.Provider()
	hugeSingle := []chat.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: strings.Repeat("x", 100<<10)},
	}
	got, err := p.Prepare(context.Background(), Preparation{
		Processing: Processing{Model: llm, ModelName: "m", Conversation: Conversation{ID: "big"}, Budgets: BudgetsForContext(32_000)},
		Messages:   hugeSingle,
	})
	if err != nil || len(got) != 2 || llm.compactCalls != 0 {
		t.Fatalf("single huge turn: len=%d calls=%d err=%v", len(got), llm.compactCalls, err)
	}

	// Ephemeral note preserved in assemblePrepared.
	withNote := append(hugeSingle, chat.Message{Role: "user", Content: "[Not from the user: note]"})
	got, err = p.Prepare(context.Background(), Preparation{
		Processing: Processing{Model: llm, ModelName: "m", Conversation: Conversation{ID: "note"}, Budgets: BudgetsForContext(32_000)},
		Messages:   withNote,
	})
	if err != nil || len(got) != 3 || got[2].Content != "[Not from the user: note]" {
		t.Fatalf("ephemeral note: %+v, %v", got, err)
	}

	// Eviction beyond maxContexts.
	for i := range maxContexts + 2 {
		_ = p.Observe(context.Background(), Processing{Conversation: Conversation{ID: fmt.Sprintf("conv-%d", i)}}, chat.Message{Role: "user", Content: "hi"})
	}
	if comp.Status("conv-0").Active {
		t.Fatal("oldest conversation was not evicted")
	}
}
