package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ouroboros/internal/chat"
	"ouroboros/internal/openai"
)

// Concurrent-safe tools in the same round run in parallel, and their results
// are committed to history in the exact order of msg.ToolCalls even when later
// calls finish first. Observer.Step is serialized so unsynchronized observers
// remain race-free.
func TestParallelToolsRunConcurrentlyAndPreserveOrder(t *testing.T) {
	bothStarted := make(chan struct{})
	var started atomic.Int32
	allowFirst := make(chan struct{})

	tool := Tool{
		Name:       "read",
		Concurrent: true,
		Run: func(_ context.Context, raw json.RawMessage) (string, error) {
			var args struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &args)
			if started.Add(1) == 2 {
				close(bothStarted)
			}
			select {
			case <-bothStarted:
			case <-time.After(3 * time.Second):
				return "", errors.New("timed out waiting for concurrent execution")
			}
			if args.ID == "first" {
				<-allowFirst
			} else {
				close(allowFirst)
			}
			return "result-" + args.ID, nil
		},
	}

	var seenResults []string
	round := 0
	llm := llmFunc(func(msgs []openai.Message) openai.Message {
		round++
		if round == 1 {
			return openai.Message{ToolCalls: []openai.ToolCall{
				{ID: "c1", Function: openai.FunctionCall{Name: "read", Arguments: `{"id":"first"}`}},
				{ID: "c2", Function: openai.FunctionCall{Name: "read", Arguments: `{"id":"second"}`}},
			}}
		}
		for _, m := range msgs {
			if m.Role == "tool" {
				seenResults = append(seenResults, m.ToolCallID+":"+m.Content)
			}
		}
		return openai.Message{Content: "done"}
	})

	// Intentionally unsynchronized slice to verify Observer.Step is serialized.
	var steps []Step
	got, err := New(llm, "gpt", "sys", tool).Run(context.Background(), "c1", "go", Observer{
		Step: func(s Step) { steps = append(steps, s) },
	})
	if err != nil || got != "done" {
		t.Fatalf("got %q, %v", got, err)
	}
	if strings.Join(seenResults, ",") != "c1:result-first,c2:result-second" {
		t.Fatalf("results out of order: %v", seenResults)
	}
	if len(steps) != 4 {
		t.Fatalf("want 4 step events, got %d", len(steps))
	}
}

// Non-concurrent tools run strictly sequentially and act as barriers between
// contiguous batches of concurrent-safe tools.
func TestMixedRoundBatchesAndSequentialBarriers(t *testing.T) {
	var (
		batch1Started atomic.Int32
		batch1Ready   = make(chan struct{})
		batch1Done    atomic.Int32
		editDone      atomic.Bool
		batch2Started atomic.Int32
		batch2Ready   = make(chan struct{})
		mutInFlight   atomic.Int32
		mutOverlap    atomic.Bool
	)

	ro := Tool{
		Name:       "read",
		Concurrent: true,
		Run: func(_ context.Context, raw json.RawMessage) (string, error) {
			var args struct {
				Batch int    `json:"batch"`
				ID    string `json:"id"`
			}
			_ = json.Unmarshal(raw, &args)
			if args.Batch == 1 {
				if editDone.Load() {
					return "", errors.New("batch 1 ran after edit")
				}
				if batch1Started.Add(1) == 2 {
					close(batch1Ready)
				}
				<-batch1Ready
				batch1Done.Add(1)
				return "r-" + args.ID, nil
			}
			if !editDone.Load() {
				return "", errors.New("batch 2 ran before edit finished")
			}
			if batch2Started.Add(1) == 2 {
				close(batch2Ready)
			}
			<-batch2Ready
			return "r-" + args.ID, nil
		},
	}

	rw := Tool{
		Name: "edit",
		Run: func(_ context.Context, raw json.RawMessage) (string, error) {
			if mutInFlight.Add(1) > 1 {
				mutOverlap.Store(true)
			}
			defer mutInFlight.Add(-1)
			if batch1Done.Load() != 2 {
				return "", errors.New("edit started before batch 1 finished")
			}
			var args struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &args)
			editDone.Store(true)
			return "e-" + args.ID, nil
		},
	}

	var seen []string
	round := 0
	llm := llmFunc(func(msgs []openai.Message) openai.Message {
		round++
		if round == 1 {
			return openai.Message{ToolCalls: []openai.ToolCall{
				{ID: "1", Function: openai.FunctionCall{Name: "read", Arguments: `{"batch":1,"id":"a"}`}},
				{ID: "2", Function: openai.FunctionCall{Name: "read", Arguments: `{"batch":1,"id":"b"}`}},
				{ID: "3", Function: openai.FunctionCall{Name: "edit", Arguments: `{"id":"e1"}`}},
				{ID: "4", Function: openai.FunctionCall{Name: "edit", Arguments: `{"id":"e2"}`}},
				{ID: "5", Function: openai.FunctionCall{Name: "read", Arguments: `{"batch":2,"id":"c"}`}},
				{ID: "6", Function: openai.FunctionCall{Name: "read", Arguments: `{"batch":2,"id":"d"}`}},
			}}
		}
		for _, m := range msgs {
			if m.Role == "tool" {
				seen = append(seen, m.ToolCallID+":"+m.Content)
			}
		}
		return openai.Message{Content: "ok"}
	})

	got, err := New(llm, "gpt", "sys", ro, rw).Respond(context.Background(), "c1", "go")
	if err != nil || got != "ok" {
		t.Fatalf("got %q, %v", got, err)
	}
	if mutOverlap.Load() {
		t.Fatal("non-concurrent tools overlapped")
	}
	want := "1:r-a,2:r-b,3:e-e1,4:e-e2,5:r-c,6:r-d"
	if strings.Join(seen, ",") != want {
		t.Fatalf("got %q, want %q", strings.Join(seen, ","), want)
	}
}

// once() image deduplication, unrepeated() line elision, and Answer.takeKept()
// are applied in the original msg.ToolCalls order even when the second call
// completes before the first.
func TestParallelDeterministicOnceUnrepeatedAndTakeKept(t *testing.T) {
	bothStarted := make(chan struct{})
	var started atomic.Int32
	secondDone := make(chan struct{})

	bigBlock := strings.Repeat("repeated line of output for deduplication testing\n", 30)
	img := chat.Image{Type: "image/png", Data: []byte("same-image-bytes")}

	tool := Tool{
		Name:       "inspect",
		Concurrent: true,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var args struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &args)
			if started.Add(1) == 2 {
				close(bothStarted)
			}
			<-bothStarted
			if args.ID == "first" {
				<-secondDone
				Show(ctx, img)
				Keep(ctx, "kept-first")
				// Direct Answer-level Keep (without per-call keptKey) still works.
				Keep(context.WithValue(context.Background(), answerKey{}, AnswerOf(ctx)), "kept-direct")
				return bigBlock, nil
			}
			Show(ctx, img)
			Keep(ctx, "kept-second")
			close(secondDone)
			return bigBlock, nil
		},
	}

	round := 0
	var secondRoundMsgs []openai.Message
	llm := llmFunc(func(msgs []openai.Message) openai.Message {
		round++
		if round == 1 {
			return openai.Message{ToolCalls: []openai.ToolCall{
				{ID: "call-1", Function: openai.FunctionCall{Name: "inspect", Arguments: `{"id":"first"}`}},
				{ID: "call-2", Function: openai.FunctionCall{Name: "inspect", Arguments: `{"id":"second"}`}},
			}}
		}
		secondRoundMsgs = msgs
		return openai.Message{Content: "done"}
	})

	got, err := New(llm, "gpt", "sys", tool).Respond(context.Background(), "c1", "go")
	if err != nil || got != "done" {
		t.Fatalf("got %q, %v", got, err)
	}

	var toolMsgs []openai.Message
	var keptContents []string
	for _, m := range secondRoundMsgs {
		if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m)
		}
		if m.Role == "user" && strings.HasPrefix(m.Content, "kept-") {
			keptContents = append(keptContents, m.Content)
		}
	}
	if len(toolMsgs) != 2 {
		t.Fatalf("want 2 tool messages, got %d", len(toolMsgs))
	}
	// call-1 keeps the image and full text; call-2 deduplicates against call-1.
	if len(toolMsgs[0].Images) != 1 || len(toolMsgs[1].Images) != 0 {
		t.Fatalf("once() did not follow call order: call-1 images=%d, call-2 images=%d", len(toolMsgs[0].Images), len(toolMsgs[1].Images))
	}
	if !strings.Contains(toolMsgs[1].Content, "call-1") {
		t.Fatalf("call-2 should reference call-1 for duplicate image: %q", toolMsgs[1].Content)
	}
	if !strings.Contains(toolMsgs[1].Content, "left out: an earlier result of this answer has them") {
		t.Fatalf("call-2 should have repeated lines elided: %q", toolMsgs[1].Content)
	}
	// Kept messages from call-1 precede call-2 (direct Answer.Context keep precedes batch commits).
	iFirst := -1
	iSecond := -1
	iDirect := -1
	for i, k := range keptContents {
		switch k {
		case "kept-first":
			iFirst = i
		case "kept-second":
			iSecond = i
		case "kept-direct":
			iDirect = i
		}
	}
	if iDirect < 0 || iFirst < 0 || iSecond < 0 || iFirst >= iSecond {
		t.Fatalf("kept messages out of order: %v", keptContents)
	}
}

// Parallel execution is bounded by maxParallelTools and handles context
// cancellation cleanly while queued waiting for a concurrency slot.
func TestParallelBoundedConcurrencyAndCancellation(t *testing.T) {
	t.Run("bounded", func(t *testing.T) {
		var inFlight, maxSeen atomic.Int32
		var mu sync.Mutex
		release := make(chan struct{})
		reachedLimit := make(chan struct{})
		var once sync.Once

		tool := Tool{
			Name:       "slow",
			Concurrent: true,
			Run: func(_ context.Context, raw json.RawMessage) (string, error) {
				cur := inFlight.Add(1)
				mu.Lock()
				if cur > maxSeen.Load() {
					maxSeen.Store(cur)
				}
				mu.Unlock()
				if cur == maxParallelTools {
					once.Do(func() { close(reachedLimit) })
				}
				<-release
				inFlight.Add(-1)
				return string(raw), nil
			},
		}

		total := maxParallelTools + 4
		calls := make([]openai.ToolCall, total)
		for i := range total {
			calls[i] = openai.ToolCall{
				ID:       fmt.Sprintf("c%d", i),
				Function: openai.FunctionCall{Name: "slow", Arguments: fmt.Sprintf(`{"n":%d}`, i)},
			}
		}

		round := 0
		llm := llmFunc(func([]openai.Message) openai.Message {
			round++
			if round == 1 {
				return openai.Message{ToolCalls: calls}
			}
			return openai.Message{Content: "ok"}
		})

		go func() {
			<-reachedLimit
			time.Sleep(10 * time.Millisecond)
			close(release)
		}()

		got, err := New(llm, "gpt", "sys", tool).Respond(context.Background(), "c1", "go")
		if err != nil || got != "ok" {
			t.Fatalf("got %q, %v", got, err)
		}
		if maxSeen.Load() != maxParallelTools {
			t.Fatalf("max in-flight = %d, want %d", maxSeen.Load(), maxParallelTools)
		}
	})

	t.Run("cancel_while_queued", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var started atomic.Int32
		allSlotsFull := make(chan struct{})
		release := make(chan struct{})
		var ranCount atomic.Int32

		tool := Tool{
			Name:       "block",
			Concurrent: true,
			Run: func(_ context.Context, _ json.RawMessage) (string, error) {
				ranCount.Add(1)
				if started.Add(1) == maxParallelTools {
					close(allSlotsFull)
				}
				<-release
				return "done", nil
			},
		}

		total := maxParallelTools + 2
		calls := make([]openai.ToolCall, total)
		for i := range total {
			calls[i] = openai.ToolCall{
				ID:       fmt.Sprintf("c%d", i),
				Function: openai.FunctionCall{Name: "block", Arguments: fmt.Sprintf(`{"n":%d}`, i)},
			}
		}

		llm := llmFunc(func([]openai.Message) openai.Message {
			return openai.Message{ToolCalls: calls}
		})

		go func() {
			<-allSlotsFull
			cancel()
			// Give the spawning loop a moment to observe ctx.Done() while all
			// semaphore slots are still held.
			time.Sleep(15 * time.Millisecond)
			close(release)
		}()

		_, err := New(llm, "gpt", "sys", tool).Respond(ctx, "c1", "go")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		if ranCount.Load() != maxParallelTools {
			t.Fatalf("expected only %d tools to start before cancel, got %d", maxParallelTools, ranCount.Load())
		}
	})
}

// Answer handoff and mixed flags stay accurate when one concurrent tool calls
// Handed(ctx) while a sibling concurrent tool does not.
func TestParallelHandoffAndMixedFlags(t *testing.T) {
	t.Run("mixed_concurrent_handoff", func(t *testing.T) {
		bothStarted := make(chan struct{})
		var started atomic.Int32
		handedDone := make(chan struct{})

		hander := Tool{
			Name:       "hand",
			Concurrent: true,
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				if started.Add(1) == 2 {
					close(bothStarted)
				}
				<-bothStarted
				Handed(ctx)
				close(handedDone)
				return "handed", nil
			},
		}
		other := Tool{
			Name:       "other",
			Concurrent: true,
			Run: func(_ context.Context, _ json.RawMessage) (string, error) {
				if started.Add(1) == 2 {
					close(bothStarted)
				}
				<-bothStarted
				// Wait until hander has incremented answer.handoffs before returning.
				<-handedDone
				return "own-work", nil
			},
		}

		round := 0
		fullReply := strings.Repeat("full answer beyond acknowledgement limit ", 10)
		llm := llmFunc(func([]openai.Message) openai.Message {
			round++
			if round == 1 {
				return openai.Message{ToolCalls: []openai.ToolCall{
					{ID: "c1", Function: openai.FunctionCall{Name: "hand", Arguments: `{}`}},
					{ID: "c2", Function: openai.FunctionCall{Name: "other", Arguments: `{}`}},
				}}
			}
			return openai.Message{Content: fullReply}
		})

		got, err := New(llm, "gpt", "sys", hander, other).Respond(context.Background(), "c1", "go")
		if err != nil || got != fullReply {
			t.Fatalf("mixed answer should not be suppressed: got %q, %v", got, err)
		}
	})

	t.Run("all_silent_concurrent", func(t *testing.T) {
		silentTool := Tool{
			Name:       "quiet",
			Concurrent: true,
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				Silent(ctx)
				return "ok", nil
			},
		}
		round := 0
		llm := llmFunc(func([]openai.Message) openai.Message {
			round++
			if round == 1 {
				return openai.Message{ToolCalls: []openai.ToolCall{
					{ID: "c1", Function: openai.FunctionCall{Name: "quiet", Arguments: `{"n":1}`}},
					{ID: "c2", Function: openai.FunctionCall{Name: "quiet", Arguments: `{"n":2}`}},
				}}
			}
			return openai.Message{Content: "ack"}
		})
		got, err := New(llm, "gpt", "sys", silentTool).Respond(context.Background(), "c1", "go")
		if err != nil || got != "" {
			t.Fatalf("all-silent answer should return empty: got %q, %v", got, err)
		}
	})
}
