package assistant

import (
	"context"
	"strings"
	"testing"

	"ouroboros/internal/agent"
	"ouroboros/internal/chat"
	"ouroboros/internal/config"
)

func TestAssistantContextWindowAndCompactionWiring(t *testing.T) {
	if got := ConfigSecrets(config.Config{APIKey: "sk-cfg"}); len(got) != 1 || got[0] != "sk-cfg" {
		t.Fatalf("ConfigSecrets = %v", got)
	}

	comp := agent.NewCompactor(agent.CompactorOptions{})
	var forgotten string
	llm := llmFunc(func(_ context.Context, _ string, msgs []chat.Message, _ []chat.Tool) (chat.Message, error) {
		if len(msgs) > 0 && strings.Contains(msgs[0].Content, "compact earlier conversation") {
			return chat.Message{Content: "## Goal\nSummary"}, nil
		}
		return chat.Message{Content: "ok", Usage: chat.Usage{Prompt: 4000, Cached: 2000}}, nil
	})
	cfg := config.Config{Access: "acc1", Model: "m-small", Name: "node", ContextProvider: agent.CompactionProvider}
	b := Builder{
		LLM:              func(string) (agent.LLM, error) { return llm, nil },
		Tools:            func() []agent.Tool { return nil },
		ContextProviders: func() []agent.ContextProvider { return []agent.ContextProvider{comp.Provider()} },
		ContextWindow: func(access, model string) int {
			if access == "acc1" && model == "m-small" {
				return 32_000
			}
			return 0
		},
		CompactionStatus: comp.Status,
		ForgetCompaction: func(id string) {
			forgotten = id
			comp.Forget(id)
		},
	}
	a := New(func() (config.Config, error) { return cfg, nil }, b, func(string, ...any) {})
	if _, err := a.Ask(context.Background(), "s1", "hello", nil); err != nil {
		t.Fatal(err)
	}
	cache := a.Cache("s1")
	if cache.ContextWindow != 32_000 || !cache.Compaction.Active {
		t.Fatalf("cache = %+v", cache)
	}
	a.Forget("s1")
	if forgotten != "s1" || comp.Status("s1").Active {
		t.Fatalf("ForgetCompaction not invoked: forgotten=%q status=%+v", forgotten, comp.Status("s1"))
	}
}

type llmFunc func(context.Context, string, []chat.Message, []chat.Tool) (chat.Message, error)

func (f llmFunc) Complete(ctx context.Context, model string, msgs []chat.Message, tools []chat.Tool) (chat.Message, error) {
	return f(ctx, model, msgs, tools)
}
