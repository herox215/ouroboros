package assistant

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/agent"
	"ouroboros/internal/config"
	"ouroboros/internal/openai"
)

// reviewLLM calls the tool fail as often as failing says, and then answers;
// asked for a review it answers reply and keeps what it was sent.
type reviewLLM struct {
	failing int
	reply   string

	mu       sync.Mutex
	reviewed []openai.Message
	effort   string
	left     time.Duration // of the time the review may take, when it was asked
}

func (l *reviewLLM) Complete(ctx context.Context, _ string, msgs []openai.Message, tools []openai.Tool) (openai.Message, error) {
	if msgs[0].Content == reviewPrompt {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.reviewed, l.effort = msgs, openai.EffortOf(ctx)
		if deadline, ok := ctx.Deadline(); ok {
			l.left = time.Until(deadline)
		}
		return openai.Message{Content: l.reply}, nil
	}
	called := 0
	for _, m := range msgs {
		called += len(m.ToolCalls)
	}
	if called >= l.failing {
		return openai.Message{Content: "done"}, nil
	}
	name, args := "fail", fmt.Sprintf(`{"why":"no %d"}`, called) // the same call again is not run

	return openai.Message{ToolCalls: []openai.ToolCall{{ID: "1", Type: "function", Function: openai.FunctionCall{Name: name, Arguments: args}}}}, nil
}

// An answer with signals is reviewed once it is given: the LLM reads the log
// of the answer, its signals and the tools of the agent, and what it remembers
// goes to the owner and into the log.
func TestAnswerWithSignalsIsReviewed(t *testing.T) {
	store := memories(t)
	llm := &reviewLLM{failing: failedTools, reply: "REMEMBER: ouro | build: ouro is built with make build.\n"}
	a, log := recorded(t, ownerConfig(), llm)
	a.builder = a.builder.WithMemories(opened(store))
	got := make(chan Remembered, 1)
	ctx := WithRemembered(context.Background(), func(r Remembered) { got <- r })
	if reply, err := a.Ask(ctx, "c", "go", nil); err != nil || reply != "done" {
		t.Fatalf("answer: %q, %v", reply, err)
	}
	var kept Remembered
	select {
	case kept = <-got:
	case <-time.After(time.Second):
		t.Fatalf("not reviewed:\n%s", strings.Join(log.take(), "\n"))
	}
	if kept.Memory.Topic != "ouro" || kept.Memory.Key != "build" || kept.Memory.Content != "ouro is built with make build." {
		t.Fatalf("remembered %+v", kept)
	}
	asked := llm.reviewed[1].Content
	for _, want := range []string{`message from the owner: "go"`, "tool fail", "- failed tools: 3 tool calls failed", "<tools>\necho: "} {
		if !strings.Contains(asked, want) {
			t.Errorf("the review is not sent %q:\n%s", want, asked)
		}
	}
	if strings.Contains(asked, "tool run") {
		t.Errorf("the review contains an obsolete run call:\n%s", asked)
	}
	if llm.effort != reviewEffort {
		t.Errorf("effort %q", llm.effort)
	}
	if llm.left <= reviewTime/2 || llm.left > reviewTime {
		t.Errorf("the review had %s left, of %s", llm.left, reviewTime)
	}
	lines := log.take()
	if last := lines[len(lines)-1]; last != `chat c: review: remembered "build"` {
		t.Errorf("last line of the log: %s", last)
	}
}

// What answers NONE remembers nothing, and an answer without signals, or one
// that is not to be reviewed, is not.
func TestNothingToRemember(t *testing.T) {
	llm := &reviewLLM{failing: failedTools, reply: "**NONE.** Nothing to remember."}
	a, log := recorded(t, ownerConfig(), llm)
	ctx := WithRemembered(context.Background(), func(Remembered) { t.Error("remembered from NONE") })
	if _, err := a.Ask(ctx, "c", "go", nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "review finishes", func() bool {
		llm.mu.Lock()
		defer llm.mu.Unlock()
		return llm.reviewed != nil
	})
	eventually(t, "log records nothing to remember", func() bool {
		for _, l := range log.take() {
			if l == "chat c: review: nothing to remember" {
				return true
			}
		}
		return false
	})

	llm = &reviewLLM{failing: 1, reply: "REMEMBER: general | k: v"}
	a, _ = recorded(t, ownerConfig(), llm)
	if _, err := a.Ask(ctx, "c", "go", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	llm.mu.Lock()
	if llm.reviewed != nil {
		llm.mu.Unlock()
		t.Fatal("an answer without signals was reviewed")
	}
	llm.mu.Unlock()

	llm = &reviewLLM{failing: failedTools, reply: "REMEMBER: general | k: v"}
	a, _ = recorded(t, ownerConfig(), llm)
	if _, err := a.Ask(context.Background(), "c", "go", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	llm.mu.Lock()
	defer llm.mu.Unlock()
	if llm.reviewed != nil {
		t.Fatal("reviewed without WithRemembered")
	}
}

// A review is told the tools the owner allows the agent.
func TestReviewTools(t *testing.T) {
	cfg := ownerConfig()
	cfg.Tools = &config.Tools{H2A: []config.Entry{{Tool: "echo"}}}
	a, _ := recorded(t, cfg, &reviewLLM{})
	tools := a.reviewTools(cfg)
	if strings.Join(tools.allowed, "|") != "echo: " {
		t.Errorf("allowed %q", tools.allowed)
	}
}

func TestFirstSentence(t *testing.T) {
	if got := firstSentence("Read a file.  Lines are\nnumbered. More."); got != "Read a file." {
		t.Errorf("got %q", got)
	}
	if got := firstSentence("v1.2 of it"); got != "v1.2 of it" {
		t.Errorf("got %q", got)
	}
	if got := firstSentence(". And then"); got != "." {
		t.Errorf("got %q", got)
	}
}

// The log a review reads keeps the message of the owner and as much of the
// end as fits.
func TestBounded(t *testing.T) {
	lines := []string{"first", "aaaa", "bbbb", "cccc"}
	if got := bounded(lines, 100); strings.Join(got, "|") != "first|aaaa|bbbb|cccc" {
		t.Errorf("all fit: %q", got)
	}
	if got := bounded(lines, 12); strings.Join(got, "|") != "first|… 2 lines left out …|cccc" {
		t.Errorf("cut: %q", got)
	}
	if got := bounded(lines, 13); strings.Join(got, "|") != "first|… 1 line left out …|bbbb|cccc" {
		t.Errorf("one cut: %q", got)
	}
	if got := bounded(nil, 10); got != nil {
		t.Errorf("none: %q", got)
	}
}

// A review that cannot be made is in the log, and remembers nothing: when the
// configuration cannot be read, the access cannot be opened or the LLM fails.
func TestReviewFails(t *testing.T) {
	tools := toolsOf{}
	a := New(func() (config.Config, error) { return config.Config{}, errors.New("no config") }, Builder{}, discard)
	if _, err := a.review(context.Background(), nil, nil, tools, review{}); err == nil {
		t.Error("reviewed without a configuration")
	}
	opened := 0 // the agent opens the access first, the review again
	a = New(func() (config.Config, error) { return ownerConfig(), nil }, Builder{
		LLM: func(string) (agent.LLM, error) {
			if opened++; opened > 1 {
				return nil, errors.New("no access")
			}
			return &titleLLM{}, nil
		},
		Tools: func() []agent.Tool { return nil },
	}, discard)
	if _, err := a.review(context.Background(), nil, nil, tools, review{}); err == nil {
		t.Error("reviewed without an access")
	}
	b, log := recorded(t, ownerConfig(), &titleLLM{err: errors.New("down")})
	var remembered int
	b.reviewed("c", []Signal{{SignalSlowTool, "bash took 42s"}}, []string{"x"}, tools, review{remembered: func(Remembered) { remembered++ }})
	if lines := log.take(); remembered != 0 || len(lines) != 1 || lines[0] != "chat c: review failed: down" {
		t.Fatalf("remembered %d, log %q", remembered, lines)
	}
}
