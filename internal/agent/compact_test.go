package agent

import (
	"strings"
	"testing"

	"ouroboros/internal/chat"
)

func TestCompactForModelSmallUnchanged(t *testing.T) {
	msgs := []chat.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: "1", Function: chat.FunctionCall{Name: "read", Arguments: `{"path":"a.go"}`}}}},
		{Role: "tool", ToolCallID: "1", Content: strings.Repeat("x", 3000)},
	}
	got := compactForModel(msgs)
	if got[3].Content != msgs[3].Content {
		t.Fatalf("small conversation should not be compacted")
	}
}

func TestCompactForModelCompactsOlderKeepsRecent(t *testing.T) {
	bigResult := strings.Repeat("line of output\n", 1500) // ~22.5 KiB
	bigWrite := `{"path":"big.sh","content":"` + strings.Repeat("a", 20000) + `"}`
	msgs := []chat.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "build project"},
	}
	// 6 tool rounds: rounds 0 and 1 should be compacted, rounds 2..5 kept verbatim.
	for i := range 6 {
		msgs = append(msgs,
			chat.Message{Role: "assistant", ToolCalls: []chat.ToolCall{{ID: "c", Function: chat.FunctionCall{Name: "write", Arguments: bigWrite}}}},
			chat.Message{Role: "tool", ToolCallID: "c", Content: bigResult},
		)
		_ = i
	}
	origResult0 := msgs[3].Content
	origArgs0 := msgs[2].ToolCalls[0].Function.Arguments

	got := compactForModel(msgs)
	if !strings.Contains(got[3].Content, "[compacted earlier tool result:") {
		t.Fatalf("expected older tool result to be compacted, got len=%d", len(got[3].Content))
	}
	if !strings.Contains(got[2].ToolCalls[0].Function.Arguments, "[compacted ") {
		t.Fatalf("expected older write args to be compacted, got len=%d", len(got[2].ToolCalls[0].Function.Arguments))
	}
	// Verify original slice was not mutated.
	if msgs[3].Content != origResult0 || msgs[2].ToolCalls[0].Function.Arguments != origArgs0 {
		t.Fatalf("compactForModel mutated input slice")
	}
	// Verify last 4 rounds (indices 6..13) stayed verbatim.
	for i := 6; i < len(got); i++ {
		if got[i].Role == "tool" && got[i].Content != bigResult {
			t.Fatalf("recent tool result at %d was unexpectedly compacted", i)
		}
		if got[i].Role == "assistant" && got[i].ToolCalls[0].Function.Arguments != bigWrite {
			t.Fatalf("recent tool args at %d were unexpectedly compacted", i)
		}
	}
}
