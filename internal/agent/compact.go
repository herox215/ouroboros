package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"ouroboros/internal/chat"
)

const (
	// compactThreshold is the approximate serialized byte size of model
	// messages above which older tool results and large write/edit tool-call
	// arguments are deterministically compacted before calling the LLM.
	compactThreshold = 80 << 10 // ~20k tokens
	// compactKeepRounds is the number of most recent assistant tool-call
	// rounds kept verbatim without compaction.
	compactKeepRounds = 4
	// compactMaxToolResult is the byte threshold above which an older tool
	// result is compacted to head + tail + byte-count note.
	compactMaxToolResult = 1500
	// compactMaxToolArgs is the byte threshold above which an older tool
	// call's JSON arguments have large string values compacted.
	compactMaxToolArgs = 1500
	compactArgValLimit = 400
	compactHeadBytes   = 400
	compactTailBytes   = 200
)

// compactForModel deterministically compacts older large tool outputs and
// large tool-call arguments when the prompt payload exceeds compactThreshold.
// It never mutates the underlying history slice or recent tool rounds, and
// requires zero extra LLM calls.
func compactForModel(msgs []chat.Message) []chat.Message {
	if len(msgs) <= 4 || approxMsgBytes(msgs) <= compactThreshold {
		return msgs
	}
	cutoff := recentRoundsCutoff(msgs, compactKeepRounds)
	if cutoff <= 2 {
		return msgs
	}
	out := make([]chat.Message, len(msgs))
	copy(out, msgs)
	for i := 2; i < cutoff; i++ {
		m := out[i]
		switch m.Role {
		case "tool":
			if len(m.Content) > compactMaxToolResult {
				m.Content = compactText(m.Content, compactHeadBytes, compactTailBytes)
				out[i] = m
			}
		case "assistant":
			if len(m.ToolCalls) > 0 {
				var cloned []chat.ToolCall
				for j, tc := range m.ToolCalls {
					if len(tc.Function.Arguments) > compactMaxToolArgs {
						if compacted, ok := compactJSONArgs(tc.Function.Arguments); ok {
							if cloned == nil {
								cloned = make([]chat.ToolCall, len(m.ToolCalls))
								copy(cloned, m.ToolCalls)
							}
							cloned[j].Function.Arguments = compacted
						}
					}
				}
				if cloned != nil {
					m.ToolCalls = cloned
					out[i] = m
				}
			}
		}
	}
	return out
}

func approxMsgBytes(msgs []chat.Message) int {
	total := 0
	for _, m := range msgs {
		total += len(m.Content) + len(m.Reasoning) + 32
		for _, tc := range m.ToolCalls {
			total += len(tc.Function.Name) + len(tc.Function.Arguments) + 32
		}
	}
	return total
}

func recentRoundsCutoff(msgs []chat.Message, keep int) int {
	seen := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) > 0 {
			seen++
			if seen >= keep {
				return i
			}
		}
	}
	return 0
}

func compactText(s string, head, tail int) string {
	if len(s) <= head+tail+64 {
		return s
	}
	h := trimUTF8Prefix(s, head)
	t := trimUTF8Suffix(s, tail)
	return fmt.Sprintf("%s\n... [compacted earlier tool result: %d bytes total] ...\n%s", h, len(s), t)
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func trimUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func compactJSONArgs(raw string) (string, bool) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || len(obj) == 0 {
		return "", false
	}
	changed := false
	for k, v := range obj {
		if s, ok := v.(string); ok && len(s) > compactArgValLimit {
			obj[k] = fmt.Sprintf("[compacted %d bytes: %s...]", len(s), strings.TrimSpace(trimUTF8Prefix(s, 80)))
			changed = true
		}
	}
	if !changed {
		return "", false
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return "", false
	}
	return string(b), true
}
