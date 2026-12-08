package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"ouroboros/internal/agent"
)

func TestThreadMessageTool(t *testing.T) {
	tool := threadMessage()

	if _, err := tool.Run(context.Background(), json.RawMessage(`{"message":"hi"}`)); err == nil || !strings.Contains(err.Error(), "sessions of the thread alone") {
		t.Fatalf("without messenger: %v", err)
	}

	direct := WithMessenger(context.Background(), &Messenger{})
	if _, err := tool.Run(direct, json.RawMessage(`{`)); err == nil {
		t.Fatal("expected decode error")
	}
	if _, err := tool.Run(direct, json.RawMessage(`{"message":"   "}`)); err == nil || !strings.Contains(err.Error(), `needs "message"`) {
		t.Fatalf("blank message: %v", err)
	}
	if _, err := tool.Run(direct, json.RawMessage(`{"message":"hi","wait":true}`)); err == nil || !strings.Contains(err.Error(), "owner writes here directly") {
		t.Fatalf("wait in direct session: %v", err)
	}
	if _, err := tool.Run(direct, json.RawMessage(`{"message":"hi","resume":"m1"}`)); err == nil || !strings.Contains(err.Error(), `"resume" goes with wait true`) {
		t.Fatalf("resume without wait: %v", err)
	}

	noResume := WithMessenger(context.Background(), &Messenger{ForThread: true})
	if _, err := tool.Run(noResume, json.RawMessage(`{"message":"hi","wait":true,"resume":"m1"}`)); err == nil || !strings.Contains(err.Error(), `"resume" goes with wait true`) {
		t.Fatalf("resume without callback: %v", err)
	}

	resumeFail := WithMessenger(context.Background(), &Messenger{
		ForThread: true,
		Resume: func(context.Context, string, string) (agent.OwnerReply, error) {
			return agent.OwnerReply{}, errTest
		},
	})
	if _, err := tool.Run(resumeFail, json.RawMessage(`{"message":"hi","wait":true,"resume":"m1"}`)); !errors.Is(err, errTest) {
		t.Fatalf("resume error: %v", err)
	}

	resumeOK := WithMessenger(context.Background(), &Messenger{
		ForThread: true,
		Resume: func(_ context.Context, text, id string) (agent.OwnerReply, error) {
			return agent.OwnerReply{Text: text + "/" + id}, nil
		},
	})
	if got, err := tool.Run(resumeOK, json.RawMessage(`{"message":"question","wait":true,"resume":"m1"}`)); err != nil || got != "The thread answered message m1:\n\nquestion/m1" {
		t.Fatalf("resume ok: %q, %v", got, err)
	}

	postFail := WithMessenger(context.Background(), &Messenger{
		ForThread: true,
		Post: func(context.Context, string, bool, bool) (string, agent.OwnerReply, error) {
			return "", agent.OwnerReply{}, errTest
		},
	})
	if _, err := tool.Run(postFail, json.RawMessage(`{"message":"hi"}`)); !errors.Is(err, errTest) {
		t.Fatalf("post error: %v", err)
	}

	postOK := WithMessenger(context.Background(), &Messenger{
		ForThread: true,
		Post: func(_ context.Context, text string, wait, _ bool) (string, agent.OwnerReply, error) {
			if wait {
				return "m2", agent.OwnerReply{Text: "approved: " + text}, nil
			}
			return "m1", agent.OwnerReply{}, nil
		},
	})
	if got, err := tool.Run(postOK, json.RawMessage(`{"message":"note"}`)); err != nil || got != "Message m1 is with the thread." {
		t.Fatalf("post without wait: %q, %v", got, err)
	}
	if got, err := tool.Run(postOK, json.RawMessage(`{"message":"ask","wait":true}`)); err != nil || got != "The thread answered message m2:\n\napproved: ask" {
		t.Fatalf("post with wait: %q, %v", got, err)
	}
}

func TestSummarizeAndQuestionMessage(t *testing.T) {
	plain := plainPermission("bash", `{"command":"ls"}`)
	if got := (asking{}).summarize(context.Background(), "bash", `{"command":"ls"}`); got != plain {
		t.Fatalf("nil llm: %+v", got)
	}

	failLLM := &titleLLM{err: errTest}
	if got := (asking{llm: failLLM, model: "m"}).summarize(context.Background(), "bash", `{"command":"ls"}`); got != plain {
		t.Fatalf("failing llm: %+v", got)
	}

	dupLLM := &titleLLM{reply: `Result: {"question":"Run ls?","once":"Yes","always":"Yes","not":"No"}`}
	if got := (asking{llm: dupLLM, model: "m"}).summarize(context.Background(), "bash", `{"command":"ls"}`); got != plain {
		t.Fatalf("duplicate options: %+v", got)
	}

	okLLM := &titleLLM{reply: "```json\n" + `{"question":"List files?","once":"Run once","always":"Always allow","not":"Do not","yes":"Listing.","no":"Skipped."}` + "\n```"}
	got := (asking{llm: okLLM, model: "m"}).summarize(context.Background(), "bash", `{"command":"ls"}`)
	want := permission{Question: "List files?", Once: "Run once", Always: "Always allow", Not: "Do not", Yes: "Listing.", No: "Skipped."}
	if got != want {
		t.Fatalf("valid summary: got %+v, want %+v", got, want)
	}

	if raw := QuestionMessage(json.RawMessage("not valid json")); raw != "not valid json" {
		t.Fatalf("invalid question json: %q", raw)
	}
	if msg := QuestionMessage(json.RawMessage(`{"question":"Pick one?","options":["A","B"]}`)); msg != "Pick one?\nOptions: A / B" {
		t.Fatalf("valid question json: %q", msg)
	}

	bot := agent.New(nil, "m", "sys", agent.Tool{Name: ToolUserQuestion})
	directBot := withMessenger(WithMessenger(context.Background(), &Messenger{}), bot)
	if sys, _ := directBot.Prompt(); !strings.Contains(sys, directHint) || len(directBot.Tools()) != 2 {
		t.Fatalf("direct withMessenger: %q, tools %d", sys, len(directBot.Tools()))
	}
	subBot := withMessenger(WithMessenger(context.Background(), &Messenger{ForThread: true}), bot)
	if sys, _ := subBot.Prompt(); !strings.Contains(sys, forThreadHint) || len(subBot.Tools()) != 1 || subBot.Tools()[0].Name != ToolThreadMessage {
		t.Fatalf("forThread withMessenger: %q, tools %+v", sys, subBot.Tools())
	}
}
