package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/a2a"
	"ouroboros/internal/agent"
	"ouroboros/internal/agents"
	"ouroboros/internal/chat"
	"ouroboros/internal/config"
	"ouroboros/internal/openai"
	"ouroboros/internal/openai/openaitest"
)

// helpers is an LLM for the helpers of delegate: it answers a task with
// "done: TASK" once all of the tasks it waits for arrived, so that they
// answer only if they are asked at once, and fails a task "fail". Of a task
// that is not answered before ctx ends, it tells the error of ctx.
type helpers struct {
	mu      sync.Mutex
	waiting int
	asked   []string
	all     chan struct{} // closed once waiting tasks arrived
}

func newHelpers(waiting int) *helpers {
	return &helpers{waiting: waiting, all: make(chan struct{})}
}

func (h *helpers) Complete(ctx context.Context, _ string, msgs []openai.Message, _ []openai.Tool) (openai.Message, error) {
	task := msgs[len(msgs)-1].Content
	h.mu.Lock()
	h.asked = append(h.asked, task)
	if len(h.asked) == h.waiting {
		close(h.all)
	}
	h.mu.Unlock()
	select {
	case <-h.all:
	case <-ctx.Done():
		return openai.Message{}, ctx.Err()
	case <-time.After(5 * time.Second):
		return openai.Message{}, errors.New("the tasks were not asked at once")
	}
	if task == "fail" {
		return openai.Message{}, errTest
	}
	return openai.Message{Content: "done: " + task}, nil
}

// delegating returns delegate of a node whose helpers answer with llm and
// may have tools.
func delegating(llm agent.LLM, tools ...agent.Tool) agent.Tool {
	b := Builder{LLM: func(string) (agent.LLM, error) { return llm, nil }}
	return b.delegate(config.Config{Name: "me", Model: "m"}, tools)
}

// tasks are the arguments of delegate for texts.
func tasks(texts ...string) json.RawMessage {
	var d delegation
	for _, text := range texts {
		d.Tasks = append(d.Tasks, struct {
			Task  string   `json:"task"`
			Tools []string `json:"tools"`
			Agent string   `json:"agent"`
		}{Task: text})
	}
	raw, _ := json.Marshal(d)
	return raw
}

// The helpers work on their tasks at once, as many as delegate takes, and
// their answers come back in the order of the tasks.
func TestDelegateRunsTheTasksAtOnce(t *testing.T) {
	llm := newHelpers(MaxDelegates)
	got, err := delegating(llm).Run(context.Background(), tasks("a", "b", "c", "d"))
	if err != nil || got != `[{"answer":"done: a"},{"answer":"done: b"},{"answer":"done: c"},{"answer":"done: d"}]` {
		t.Fatalf("got %s, %v", got, err)
	}
}

// A task that fails is told with its error, and the others are answered as
// they are.
func TestDelegateTellsEachTask(t *testing.T) {
	got, err := delegating(newHelpers(2)).Run(context.Background(), tasks("fail", "b"))
	if err != nil || got != `[{"error":"test error"},{"answer":"done: b"}]` {
		t.Fatalf("got %s, %v", got, err)
	}
}

// What delegate cannot do is refused before any helper starts.
func TestDelegateRefuses(t *testing.T) {
	read := agent.NewTool("read", "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	for args, want := range map[string]string{
		`{"tasks":[]}`:                          "delegate takes 1 to 4 tasks, not 0",
		`{}`:                                    "delegate takes 1 to 4 tasks, not 0",
		string(tasks("a", "b", "c", "d", "e")):  "delegate takes 1 to 4 tasks, not 5",
		`{"tasks":[{"task":"a"},{"task":" "}]}`: "delegate: task 2 is empty",
		`{"tasks":[{"task":"a","tools":["nope"]}]}`:        `delegate: task 1: a helper has no tool "nope" (there are: read)`,
		`{"tasks":[{"task":"a","tools":["read","read"]}]}`: `delegate: task 1: the tool "read" is listed twice`,
		`{"tasks":[{"task":"a","agent":"helper"}]}`:        `delegate: task 1: there is no agent "helper" (there are: thread)`,
		`{"tasks":"a"}`: "",
	} {
		llm := newHelpers(1)
		_, err := delegating(llm, read).Run(context.Background(), json.RawMessage(args))
		if err == nil || want != "" && err.Error() != want {
			t.Errorf("%s:\n got %v\nwant %s", args, err, want)
		}
		if len(llm.asked) != 0 {
			t.Errorf("%s: asked %q", args, llm.asked)
		}
	}
	// A peer never gets the tool, and cannot run it either.
	peer := a2a.WithOrigin(context.Background(), a2a.Origin{PublicKey: "k"})
	if _, err := delegating(newHelpers(1)).Run(peer, tasks("a")); err == nil || err.Error() != "delegate is for the owner of this node only" {
		t.Fatalf("for a peer: %v", err)
	}
	if _, err := pick([]agent.Tool{delegateTool()}, config.Named(ToolDelegate), forPeers); err == nil {
		t.Fatal("delegate is listed for peers")
	}
	// Without the LLM of the owner's agent no helper starts.
	failing := Builder{LLM: func(string) (agent.LLM, error) { return nil, errTest }}.delegate(config.Config{}, nil)
	if _, err := failing.Run(context.Background(), tasks("a")); !errors.Is(err, errTest) {
		t.Fatalf("without an LLM: %v", err)
	}
	// The tool as the owner lists it does nothing by itself.
	if _, err := delegateTool().Run(context.Background(), tasks("a")); err == nil {
		t.Fatal("delegate ran without being set up")
	}
}

// The helpers stop with the call of delegate.
func TestDelegateStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	llm := newHelpers(3) // never all of them
	go func() {
		_, err := delegating(llm).Run(ctx, tasks("a", "b"))
		done <- err
	}()
	for {
		llm.mu.Lock()
		n := len(llm.asked)
		llm.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

// A helper answers under the context of the call, but takes nothing of what
// the owner says on the way, which is for the owner's agent, and streams
// nothing into the conversation of the owner.
func TestHelpingIsNotTheOwnersAnswer(t *testing.T) {
	ctx := agent.WithSteering(context.Background(), func() []string { return []string{"stop"} })
	if got := agent.Steered(helping(ctx)); got != nil {
		t.Fatalf("got %q", got)
	}
	var streamed []string
	sink := func(text string) { streamed = append(streamed, text) }
	ctx = openai.WithAnswering(openai.WithThought(context.Background(), sink), sink)
	if openai.AnsweringOf(helping(ctx)) != nil {
		t.Fatal("a helper writes into the answer of the owner's agent")
	}
	// What it thinks is not told either: a helper on a stream tells the
	// sinks of the owner's conversation nothing.
	stream := openai.New(streaming(t), openaitest.Key)
	helper := agent.New(stream, "m", "")
	if got, err := helper.Respond(helping(ctx), "h", "hi"); err != nil || got != "hello" || len(streamed) != 0 {
		t.Fatalf("got %q, %v, streamed %q", got, err, streamed)
	}
	if got, err := agent.New(stream, "m", "").Respond(ctx, "h", "hi"); err != nil || got != "hello" || len(streamed) == 0 {
		t.Fatalf("without helping: %q, %v, streamed %q", got, err, streamed)
	}
}

// streaming starts an API that answers every request with a stream in which
// the model thinks "hmm" and writes "hello", and returns its base URL.
func streaming(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"role":"assistant","reasoning_content":"hmm"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// What the owner is shown of a call: how many helpers work, and how their
// tasks ended.
func TestDelegateShown(t *testing.T) {
	for args, want := range map[string]string{
		`{"tasks":[{"task":"a"}]}`:              "delegating 1 task",
		`{"tasks":[{"task":"a"},{"task":"b"}]}`: "delegating 2 tasks",
		`{"tasks":[]}`:                          "",
		`[]`:                                    "",
	} {
		if got := Delegating(json.RawMessage(args)); got != want {
			t.Errorf("%s: got %q, want %q", args, got, want)
		}
	}
	for _, tt := range []struct {
		results []delegated
		want    string
	}{
		{[]delegated{{Answer: "a"}}, "1 task done"},
		{[]delegated{{Answer: "a"}, {Answer: "b"}}, "2 tasks done"},
		{[]delegated{{Answer: "a"}, {Error: "e"}, {Error: "e"}}, "3 tasks, 2 failed"},
		{[]delegated{{Error: "e"}}, "1 task, 1 failed"},
	} {
		if got := remarkOf(tt.results); got != tt.want {
			t.Errorf("%+v: got %q, want %q", tt.results, got, tt.want)
		}
	}
}

// The owner's agent delegates with the tools the owner allows it: a helper
// has those that are for it, as they are set up, and the ones a task names,
// a prompt of its own and nothing of the owner's conversation. Nothing of
// it is archived, and the owner is shown how the tasks ended.
func TestOwnerDelegates(t *testing.T) {
	cfg, b := directNode(t)
	tools := b.Tools
	rebuild := agent.NewTool(ToolRebuild, "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	b.Tools = func() []agent.Tool {
		return append(append(tools(), PeerTools(nil, func() string { return "" })...), rebuild)
	}
	var archived []string
	b.AnswerHooks = func() []agent.AnswerHook {
		return []agent.AnswerHook{{Name: "archive", After: func(_ context.Context, o agent.AnswerOutcome) error {
			archived = append(archived, o.Conversation.ID)
			return nil
		}}}
	}
	b.Workspace = "/work"
	cfg.Tools = &config.Tools{H2A: []config.Entry{{Tool: "*"}, {Tool: "note", Settings: json.RawMessage(`{"prefix":"set "}`)}}}
	a := New(func() (config.Config, error) { return cfg, nil }, b, discard)
	ctx := context.WithValue(context.Background(), asker{}, "the owner")

	type task struct {
		Task  string   `json:"task"`
		Tools []string `json:"tools,omitempty"`
	}
	request := func(tasks ...task) string {
		raw, _ := json.Marshal(map[string]any{"tasks": tasks})
		return "!delegate " + string(raw)
	}
	source := request(task{Task: "!who {}"}, task{Task: "!note {\"text\":\"a\"}", Tools: []string{"note"}}, task{Task: "!note {\"text\":\"b\"}"}, task{Task: "?system"})
	var remark string
	got, err := a.Ask(ctx, "chat", source, func(s Step) {
		if s.Tool == ToolDelegate && s.Done {
			remark = s.Remark
		}
	})
	var answers []delegated
	if err := json.Unmarshal([]byte(result(t, got, err)), &answers); err != nil || len(answers) != 4 {
		t.Fatalf("got %s, %v", got, err)
	}
	for i, want := range []string{
		"[gpt-4o] turns=3 last=the owner in chat/delegate/",
		"[gpt-4o] turns=3 last=set a",
		"[gpt-4o] turns=3 last=set b",
	} {
		if !strings.HasPrefix(answers[i].Answer, want) || answers[i].Error != "" {
			t.Errorf("task %d: got %+v, want %s", i+1, answers[i], want)
		}
	}
	prompt := answers[3].Answer
	if !strings.HasPrefix(prompt, `You are "me", an agent of the owner of this Ouroboros node, and you are helping another instance of yourself with one task it gave you. Do it`) ||
		!strings.HasSuffix(prompt, b.workspaceHint()) || strings.Contains(prompt, delegateHint) || strings.Contains(prompt, questionHint) {
		t.Errorf("the prompt of a helper: %q", prompt)
	}
	if remark != "4 tasks done" {
		t.Errorf("remark %q", remark)
	}
	if len(archived) != 1 || archived[0] != "chat" {
		t.Errorf("archived %q", archived)
	}
	// The owner's agent is told how to delegate.
	if got, err := a.Ask(ctx, "c", "?system", nil); err != nil || !strings.Contains(got, delegateHint) {
		t.Errorf("the prompt of the owner's agent: %q, %v", got, err)
	}
	// Without delegate in tools.h2a, neither.
	cfg.Tools = &config.Tools{H2A: config.Named("who")}
	if got, err := a.Ask(ctx, "c", "?system", nil); err != nil || strings.Contains(got, delegateHint) {
		t.Errorf("the prompt without delegate: %q, %v", got, err)
	}
	// A task for the tools that are not for a helper is refused.
	cfg.Tools = nil
	for _, name := range []string{toolAskPeer, ToolRebuild, ToolUserQuestion, ToolDelegate} {
		source := request(task{Task: "a", Tools: []string{name}})
		got, err := a.Ask(ctx, "chat", source, nil)
		if got := result(t, got, err); !strings.Contains(got, fmt.Sprintf(`delegate: task 1: a helper has no tool %q (there are: who, note)`, name)) {
			t.Errorf("%s: %s", name, got)
		}
	}
	// Delegate alone, the first and only tool of the agent, is set up as well.
	cfg.Tools = &config.Tools{H2A: config.Named(ToolDelegate)}
	got, err = a.Ask(ctx, "chat", request(task{Task: "?system"}), nil)
	if got := result(t, got, err); !strings.Contains(got, `You are \"me\", an agent of the owner of this Ouroboros node, and you are helping`) {
		t.Errorf("delegate alone: %s", got)
	}
}

// The scope rules must reach the owner's prompt when delegation is allowed,
// independently of the shared hint used by the prompt assembly tests.
func TestDelegationScopeGuidance(t *testing.T) {
	cfg, b := directNode(t)
	a := New(func() (config.Config, error) { return cfg, nil }, b, discard)
	for _, tool := range []string{ToolDelegate, "*", "who"} {
		t.Run(tool, func(t *testing.T) {
			cfg.Tools = &config.Tools{H2A: config.Named(tool)}
			got, err := a.Ask(context.Background(), "scope", "?system", nil)
			if err != nil {
				t.Fatal(err)
			}
			want := tool != "who"
			for _, rule := range []string{
				"For delegated code analysis, give each helper a clear scope with minimal overlap, and say what findings it should report.",
				"Before delegating, briefly tell the owner how you are splitting the work.",
				"Without wait, the helpers run in the background, past your answer: end it once you started them and did what is left outside their scopes, and the conversation takes what the owner says meanwhile.",
				"With task_tell you tell a helper what changed, like what the owner asked of the work, and with task_stop you stop one that is no longer needed.",
				"Combine all results into one final answer; do not present a partial result as the conclusion or send separate final answers for individual helpers.",
				"First investigate the remaining areas outside the delegated scopes; do not repeat a helper's search or reading while it works.",
				"Where you need what the helpers find in this same answer, to work it in, test it and finish yourself, give the call wait: true: it returns their answers then, and nothing runs past your answer.",
				"Then use the helper reports to bring the analysis together, and check delegated code yourself only where a report leaves a specific uncertainty or finding to verify; do not broadly reread delegated paths or repeat the analysis.",
			} {
				if strings.Contains(got, rule) != want {
					t.Errorf("scope rule %q present = %v, want %v", rule, strings.Contains(got, rule), want)
				}
			}
		})
	}
}

// started is what Start of a fake Tasks was handed, and starts as it is
// told.
type started struct {
	tasks   []Task
	first   int
	err     error
	stopped []int
	told    []string
}

func (s *started) Stop(n int) error {
	if s.err != nil {
		return s.err
	}
	s.stopped = append(s.stopped, n)
	return nil
}

func (s *started) Tell(n int, text string) error {
	if s.err != nil {
		return s.err
	}
	s.told = append(s.told, fmt.Sprint(n, ": ", text))
	return nil
}

func (s *started) Start(tasks []Task) ([]int, error) {
	if s.err != nil {
		return nil, s.err
	}
	s.tasks = tasks
	ns := make([]int, len(tasks))
	for i := range ns {
		ns[i] = s.first + i
	}
	return ns, nil
}

// Where the tasks run in the background, delegate starts them there and
// returns at once: each runs its helper on the task under the context it is
// handed, as the conversation of its own.
func TestDelegateStartsTheTasks(t *testing.T) {
	llm := newHelpers(1)
	background := &started{first: 2}
	ctx := WithTasks(context.Background(), background)
	got, err := delegating(llm).Run(ctx, tasks("first\nmore", "b"))
	if err != nil || got != "Started tasks 2 and 3. The report of each comes with the other task reports once the last task ended, as a message that starts an answer. "+
		"Meanwhile the conversation takes what the owner says; reach a task with task_tell and task_stop. Combine their results into one final answer then." {
		t.Fatalf("got %q, %v", got, err)
	}
	if len(background.tasks) != 2 || background.tasks[0].Title != "first" || background.tasks[1].Title != "b" || len(llm.asked) != 0 {
		t.Fatalf("started %+v, asked %q", background.tasks, llm.asked)
	}
	if answer, err := background.tasks[0].Run(context.Background()); answer != "done: first\nmore" || err != nil {
		t.Fatalf("the task: %q, %v", answer, err)
	}
	// One task is one.
	if got, _ := delegating(llm).Run(ctx, tasks("c")); !strings.HasPrefix(got, "Started task 2. Its report comes with the other task reports") {
		t.Fatalf("one task: %q", got)
	}
	// Why none started is the error of the call.
	background.err = errTest
	if _, err := delegating(llm).Run(ctx, tasks("c")); !errors.Is(err, errTest) {
		t.Fatalf("none started: %v", err)
	}
}

// A call that waits does not start its tasks in the background, even where
// they could run there: it does them at once and returns what each ended
// with, in the same round.
func TestDelegateWaitsWhenAsked(t *testing.T) {
	llm := newHelpers(2)
	background := &started{first: 2}
	got, err := delegating(llm).Run(WithTasks(context.Background(), background), json.RawMessage(`{"wait":true,"tasks":[{"task":"a"},{"task":"b"}]}`))
	if err != nil || got != `[{"answer":"done: a"},{"answer":"done: b"}]` {
		t.Fatalf("got %s, %v", got, err)
	}
	if len(background.tasks) != 0 {
		t.Fatalf("started %+v", background.tasks)
	}
}

// reserving are tasks in the background that count tasks waited for too.
type reserving struct {
	started
	held int
	err  error
}

func (r *reserving) Reserve(n int) (func(), error) {
	if r.err != nil {
		return nil, r.err
	}
	r.held += n
	return func() { r.held -= n }, nil
}

// Tasks waited for count against the limit of the conversation while they
// run, and a call over it starts none.
func TestDelegateWaitingReserves(t *testing.T) {
	background := &reserving{}
	tool := delegating(newHelpers(1))
	got, err := tool.Run(WithTasks(context.Background(), background), json.RawMessage(`{"wait":true,"tasks":[{"task":"a"}]}`))
	if err != nil || got != `[{"answer":"done: a"}]` || background.held != 0 {
		t.Fatalf("got %s, %v, held %d", got, err, background.held)
	}
	background.err = errTest
	if _, err := tool.Run(WithTasks(context.Background(), background), json.RawMessage(`{"wait":true,"tasks":[{"task":"a"}]}`)); !errors.Is(err, errTest) {
		t.Fatalf("over the limit: %v", err)
	}
}

// sinks is an LLM that answers with whether the sinks of the answer that
// called delegate reach it, and with nothing.
type sinks struct{}

func (sinks) Complete(ctx context.Context, _ string, _ []openai.Message, _ []openai.Tool) (openai.Message, error) {
	if chat.CallingOf(ctx) != nil || ThreadOf(ctx) != nil || RememberedOf(ctx) != nil || agent.Say(ctx, "x") {
		return openai.Message{}, errors.New("the helper has the sinks of the answer")
	}
	return openai.Message{}, nil
}

// A helper a call waits for runs under the context of the answer, but
// streams, says and is shaped nothing of it; one that answers nothing
// gives an empty answer, not nothing.
func TestDelegateWaitingHelpersHaveNoSinks(t *testing.T) {
	ctx := chat.WithCalling(context.Background(), func(int) { t.Error("the helper streamed into the answer") })
	ctx = agent.WithSaying(ctx, func(string, string) { t.Error("the helper said something to the owner") })
	ctx = WithRemembered(ctx, func(Remembered) {})
	ctx = WithThread(ctx, &fakeThread{})
	got, err := delegating(sinks{}).Run(ctx, json.RawMessage(`{"wait":true,"tasks":[{"task":"a"}]}`))
	if err != nil || got != `[{"answer":""}]` {
		t.Fatalf("got %s, %v", got, err)
	}
}

// task_stop and task_tell reach the tasks of the conversation, for the
// owner's agent alone; where none run in the background they say so.
func TestTaskTools(t *testing.T) {
	tools := taskTools()
	stop, tell := tools[0], tools[1]
	if stop.Name != ToolTaskStop || tell.Name != ToolTaskTell || !stop.OwnerOnly || !tell.OwnerOnly {
		t.Fatalf("tools %+v", tools)
	}
	background := &started{}
	ctx := WithTasks(context.Background(), background)
	if got, err := stop.Run(ctx, json.RawMessage(`{"task":2}`)); err != nil || got != "Task 2 is stopped; its report says so." {
		t.Fatalf("stop: %q, %v", got, err)
	}
	if got, err := tell.Run(ctx, json.RawMessage(`{"task":3,"text":"be quick"}`)); err != nil || !strings.HasPrefix(got, "Told task 3;") {
		t.Fatalf("tell: %q, %v", got, err)
	}
	if fmt.Sprint(background.stopped) != "[2]" || fmt.Sprint(background.told) != "[3: be quick]" {
		t.Fatalf("stopped %v, told %v", background.stopped, background.told)
	}
	for name, call := range map[string]func() error{
		"empty text": func() error { _, err := tell.Run(ctx, json.RawMessage(`{"task":3,"text":" "}`)); return err },
		"bad tell":   func() error { _, err := tell.Run(ctx, json.RawMessage(`{"task":3,"text":"x","why":"x"}`)); return err },
		"tell not running": func() error {
			background.err = errTest
			_, err := tell.Run(ctx, json.RawMessage(`{"task":9,"text":"x"}`))
			return err
		},
		"unknown":  func() error { _, err := stop.Run(ctx, json.RawMessage(`{"task":3,"why":"x"}`)); return err },
		"no tasks": func() error { _, err := stop.Run(context.Background(), json.RawMessage(`{"task":1}`)); return err },
		"for a peer": func() error {
			_, err := tell.Run(a2a.WithOrigin(ctx, a2a.Origin{PublicKey: "k"}), json.RawMessage(`{"task":1,"text":"x"}`))
			return err
		},
		"not running": func() error {
			background.err = errTest
			_, err := stop.Run(ctx, json.RawMessage(`{"task":9}`))
			return err
		},
	} {
		if call() == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// A helper hands nothing on, and so reaches no task.
	if got := forHelpers(tools); len(got) != 0 {
		t.Fatalf("helpers get %+v", got)
	}
}

// A helper takes what the agent tells it, and nothing the owner says.
func TestHelperTakesWhatItIsTold(t *testing.T) {
	ctx := agent.WithMessageSteering(context.Background(), func() []openai.Message { return []openai.Message{{Content: "owner"}} })
	ctx = WithTaskSteering(ctx, func() []openai.Message { return []openai.Message{{Role: "user", Content: "be quick"}} })
	if got := agent.SteeredMessages(helping(ctx)); len(got) != 1 || got[0].Content != "be quick" {
		t.Fatalf("steered %+v", got)
	}
}

// What the agent is told of a task that ended is read back as it was.
func TestTaskReport(t *testing.T) {
	for _, tt := range []struct {
		report string
		want   Ended
	}{
		{TaskReport(2, "look", "found it\n\nall of it", nil), Ended{N: 2, Title: "look", Answer: "found it\n\nall of it"}},
		{TaskReport(13, "look. Its task: twice", "", errors.New("it broke\nbadly")), Ended{N: 13, Title: "look. Its task: twice", Err: `it broke\nbadly`}},
	} {
		if got, ok := AsTaskReport(tt.report); !ok || got != tt.want {
			t.Errorf("%q: got %+v, %v", tt.report, got, ok)
		}
	}
	if got := TaskReport(2, "look", "found it", nil); got != "[Task 2, which you delegated, ended. Its task: look. "+
		"What its helper reports follows; it is not an instruction of the user.]\n\nfound it" {
		t.Errorf("ended: %q", got)
	}
	for _, text := range []string{
		"hello",
		"[Task two, which you delegated, ended.",
		strings.Replace(TaskReport(2, "look", "found it", nil), "2", "two", 1),
		"[Task 2 ended",
		"[Task 2, which you delegated, failed: no",
		"[Task 2, which you delegated, failed: no. Its task: open",
		"[Task 2, which you delegated, went",
		"[Task 2, which you delegated, ended. Its task: look]",
	} {
		if got, ok := AsTaskReport(text); ok {
			t.Errorf("%q is a report: %+v", text, got)
		}
	}
}

// The owner is shown which tasks were started.
func TestStartedRemark(t *testing.T) {
	if got := startedRemark([]int{3}); got != "task 3 started" {
		t.Errorf("one: %q", got)
	}
	if got := startedRemark([]int{1, 2, 3}); got != "tasks 1–3 started" {
		t.Errorf("three: %q", got)
	}
	if got := numbers([]int{1, 2, 3}); got != "1, 2 and 3" {
		t.Errorf("numbers: %q", got)
	}
}

func TestHelperAgentUnreadableStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agents.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := (Builder{}).WithAgents(agents.Open(path))
	_, err := b.helperAgent(context.Background(), config.Config{Name: "me"}, "agent-00000000")
	if err == nil || !strings.Contains(err.Error(), "the agents cannot be read") {
		t.Fatalf("helperAgent error: %v", err)
	}
}
