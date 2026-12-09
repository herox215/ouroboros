package assistant

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"ouroboros/internal/agent"
	"ouroboros/internal/config"
	"ouroboros/internal/openai"
	"ouroboros/internal/openai/openaitest"
	"ouroboros/internal/workdir"
)

func TestExtensionsOwnerFlow(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServerWithKey(t, ""), Model: "m", Name: "node", ContextProvider: "p"}
	var conversations []agent.Conversation
	var logs []string
	log := func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) }
	provider := agent.ContextProvider{Name: "p", Prepare: func(_ context.Context, p agent.Preparation) ([]openai.Message, error) {
		conversations = append(conversations, p.Conversation)
		return append(append([]openai.Message{p.Messages[0]}, p.Context...), p.Messages[1:]...), nil
	}}
	b := Builder{LLM: overHTTP, Tools: func() []agent.Tool { return nil }, ContextProviders: func() []agent.ContextProvider { return []agent.ContextProvider{provider} }, AnswerHooks: func() []agent.AnswerHook {
		return []agent.AnswerHook{{Name: "post", Before: func(context.Context, agent.Preparation) ([]openai.Message, error) {
			return []openai.Message{{Role: "system", Content: "hook context"}}, nil
		}, After: func(context.Context, agent.AnswerOutcome) error { return errors.New("post failed") }}}
	}}
	owner := New(func() (config.Config, error) { return cfg, nil }, b, log)
	if _, ok := owner.Inspection("id"); ok {
		t.Fatal("unexpected snapshot")
	}
	contents, err := owner.Contents("id")
	if err != nil || len(contents.Messages) != 0 {
		t.Fatal(contents, err)
	}
	reply, err := owner.Ask(context.Background(), "id", "owner", nil)
	if err != nil || !strings.Contains(reply, "last=owner") {
		t.Fatal(reply, err)
	}
	snapshot, ok := owner.Inspection("id")
	if !ok || len(snapshot.Messages) != 3 || len(snapshot.Diagnostics) != 1 {
		t.Fatal(snapshot)
	}
	contents, err = owner.Contents("id")
	if err != nil || contents.System != "" || contents.Messages[1].Content != "hook context" {
		t.Fatal(contents, err)
	}
	// The system prompt is the one of the project the conversation is in now.
	contents, err = owner.ContentsContext(workdir.With(context.Background(), "/project"), "id")
	if err != nil || contents.Messages[0].Role != "system" || !strings.Contains(contents.Messages[0].Content, `"/project"`) {
		t.Fatal(contents, err)
	}
	if owner.Context("id") == 0 {
		t.Fatal("missing actual size")
	}
	if !strings.Contains(strings.Join(logs, "\n"), "plugin post after failed") {
		t.Fatal("owner diagnostic not logged", logs)
	}
	if len(conversations) != 1 || conversations[0].ID != "id" {
		t.Fatal(conversations)
	}
	// Changing selection must rebuild the agent, and invalid selections fail.
	cfg.ContextProvider = "missing"
	if _, err = owner.Ask(context.Background(), "id", "next", nil); !errors.Is(err, agent.ErrContextProvider) {
		t.Fatal(err)
	}
	cfg.ContextProvider = ""
	if _, err = owner.Ask(context.Background(), "id", "next", nil); err != nil {
		t.Fatal(err)
	}
	if len(conversations) != 1 {
		t.Fatal("inactive provider invoked")
	}
}

func TestContentsPreparationFailure(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServerWithKey(t, ""), Model: "m", Name: "node", ContextProvider: "p"}
	boom := errors.New("prepare failed")
	b := Builder{LLM: overHTTP, Tools: func() []agent.Tool { return nil }, ContextProviders: func() []agent.ContextProvider {
		return []agent.ContextProvider{{Name: "p", Prepare: func(context.Context, agent.Preparation) ([]openai.Message, error) { return nil, boom }}}
	}}
	a := New(func() (config.Config, error) { return cfg, nil }, b, discard)
	if _, err := a.Ask(context.Background(), "id", "hi", nil); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	c, err := a.Contents("id")
	if !errors.Is(err, boom) || len(c.Messages) != 0 || a.Context("id") != 0 {
		t.Fatal(c, err)
	}
}
