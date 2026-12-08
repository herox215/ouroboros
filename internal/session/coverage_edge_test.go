package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/assistant"
)

type plainEffortAssistant struct {
	Assistant
}

func TestSessionCoverageEdges(t *testing.T) {
	if got := answered("plain answer"); got != "plain answer" {
		t.Fatalf("answered plain: %q", got)
	}

	ctx := context.Background()
	s, _, l := archived(t, &fakeAgent{model: "m", note: errors.New("no note")}, fileArchive(t), time.Now())

	// directory.go: SetAgent invalid ID, keepAgent archive failure, and closed service.
	if err := s.SetAgent(ctx, "../bad", ""); err == nil {
		t.Fatal("expected invalid id for SetAgent")
	}
	if err := s.SetAgent(ctx, "s1", ""); err != nil {
		t.Fatal(err)
	}
	if !l.has("the agent of the session s1 cannot be kept") {
		t.Fatalf("log %q", l.lines)
	}

	// picture.go: keepPicture archive failure.
	s.mu.Lock()
	se := s.get("s1")
	s.mu.Unlock()
	s.keepPicture(se, "chart.png")
	if !l.has("the picture chart.png of the session s1 cannot be kept") {
		t.Fatalf("log %q", l.lines)
	}

	// session.go: SetEffort validation, archive failure, and agentID unreadable archive.
	if err := s.SetEffort(ctx, "../bad", "low"); err == nil {
		t.Fatal("expected invalid id for SetEffort")
	}
	if err := s.SetEffort(ctx, "s1", "bogus"); !errors.Is(err, ErrNoEffort) {
		t.Fatalf("invalid effort: %v", err)
	}
	if err := s.SetEffort(ctx, "s1", "low"); err != nil {
		t.Fatal(err)
	}
	if !l.has("the effort of the session s1 cannot be kept") {
		t.Fatalf("log %q", l.lines)
	}
	s.mu.Lock()
	if got := s.agentID("unloaded"); got == "" {
		t.Fatal("expected fallback thread agent")
	}
	s.mu.Unlock()
	if !l.has("the agent of the session unloaded cannot be read") {
		t.Fatalf("log %q", l.lines)
	}

	s.Close()
	if err := s.SetAgent(ctx, "s1", ""); !errors.Is(err, ErrStopped) {
		t.Fatalf("closed SetAgent: %v", err)
	}
	if err := s.SetEffort(ctx, "s1", "low"); !errors.Is(err, ErrStopped) {
		t.Fatalf("closed SetEffort: %v", err)
	}

	// session.go: take returns without starting when closed.
	s.mu.Lock()
	s.node.mu.Lock()
	s.take(se, s.node, "queued change", false)
	s.node.mu.Unlock()
	s.mu.Unlock()

	// session.go: effort falls back to Assistant.Effort when Assistant is not an efforter.
	plainSvc := New(plainEffortAssistant{Assistant: &fakeAgent{effort: "medium"}})
	defer plainSvc.Close()
	plainSvc.mu.Lock()
	plainSe := plainSvc.get("s1")
	plainSvc.mu.Unlock()
	if got := plainSvc.effort(plainSe); got != "medium" {
		t.Fatalf("plain effort: %q", got)
	}
}

func TestTakenReviewAndParkedRoutedQuestion(t *testing.T) {
	var s *Service
	calls := make(chan string, 4)
	s, _, _ = archived(t, &fakeAgent{run: func(ctx context.Context, text string, _ func(assistant.Step), _ func(string)) (string, error) {
		calls <- text
		if text == "first" {
			assistant.Reviewer(ctx)(assistant.SuggestedTask("tighten check", nil))
		}
		if text == "park-routed" {
			s.mu.Lock()
			se := s.sessions["s2"]
			se.parked = json.RawMessage(`{"question":"Proceed?"}`)
			se.parkedRouted = true
			s.mu.Unlock()
		}
		return "ok", nil
	}}, t.TempDir(), time.Now())

	ctx := context.Background()
	if err := s.Ask(ctx, "s1", "first"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-calls:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for taken review follow-up")
		}
	}

	asked(t, s, "s2", "park-routed")
	s.answers.Wait()
}

func TestThreadMessageAndTopicEvidenceEdges(t *testing.T) {
	s := service(t, &fakeAgent{})
	ctx := context.Background()
	s.mu.Lock()
	se := s.get("s1")
	s.mu.Unlock()

	// post without waiting notifies the thread and returns immediately.
	id, reply, err := s.post(ctx, se, "progress update", nil, false, false, "")
	if err != nil || id == "" || reply.Text != "" {
		t.Fatalf("post no-wait: %q, %+v, %v", id, reply, err)
	}

	// answerMessage with canceled context or blank text.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := s.answerMessage(canceled, "m1", "hi", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled answerMessage: %v", err)
	}
	if _, _, err := s.answerMessage(ctx, "m1", "   ", false); !errors.Is(err, ErrEmpty) {
		t.Fatalf("empty answerMessage: %v", err)
	}

	// Wait for an answer, reject a second concurrent wait, then answer via threading.Send with own=true.
	waitCtx, stopWait := context.WithCancel(ctx)
	defer stopWait()
	type postOutcome struct {
		reply string
		err   error
	}
	done := make(chan postOutcome, 1)
	go func() {
		_, r, err := s.post(waitCtx, se, "which branch?", nil, true, false, "msg12345")
		done <- postOutcome{reply: r.Text, err: err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		waiting := se.waiting
		s.mu.Unlock()
		if waiting == "msg12345" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session did not enter waiting state")
		}
		time.Sleep(time.Millisecond)
	}

	if _, _, err := s.post(ctx, se, "another?", nil, true, false, ""); !errors.Is(err, errAsked) {
		t.Fatalf("concurrent wait: %v", err)
	}

	if _, outcome, err := (threading{s: s}).Send(ctx, "", "use main", "msg12345", true); err != nil || !strings.Contains(outcome, "goes on") {
		t.Fatalf("threading.Send messageID: %q, %v", outcome, err)
	}
	got := <-done
	if got.err != nil || got.reply != ownAnswer+"use main" {
		t.Fatalf("own reply: %+v", got)
	}

	// clipEnds clips strings longer than 2*relayKept+len(relayGap).
	long := strings.Repeat("a", 3*relayKept)
	if clipped := clipEnds(long); !strings.Contains(clipped, relayGap) || len(clipped) >= len(long) {
		t.Fatalf("clipEnds: len=%d", len(clipped))
	}

	// concernEvidence records completed Asked events as user statements.
	ev := concernEvidence([]Event{
		{Kind: Asked, Args: json.RawMessage(`{"question":"Deploy?"}`)},
		{Kind: Asked, Done: true, Text: "Yes, deploy"},
	})
	if len(ev) != 2 || ev[0].Role != "assistant" || ev[1].Role != "user" || ev[1].Content != "Yes, deploy" {
		t.Fatalf("concernEvidence: %+v", ev)
	}
}
