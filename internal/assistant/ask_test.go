package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/agent"
	"ouroboros/internal/config"
	"ouroboros/internal/openai"
	"ouroboros/internal/openai/openaitest"
)

// codeSearchRule is what exploreHint says of a search in the code of a
// repository, written out so that removing it cannot silently change the
// prompt and its expectation together.
const codeSearchRule = `Search the code of a repository once, with a path, a pattern and a glob that span what you look for, ` +
	`or with one ` + "`grep -rn`" + ` over the directory where bash is what answers it: ` +
	`several narrow searches in a row, each only telling you how to narrow the next, cost a round of the answer each.`

// accesses is what a test says of the accesses of a node.
type accesses struct {
	rev, label string
	secrets    []string
}

func (a *accesses) Revision(string) string { return a.rev }
func (a *accesses) Label(string) string    { return a.label }
func (a *accesses) Secrets() []string      { return a.secrets }

// overHTTP is the LLM of a node as it runs, for a test: the access is the
// endpoint of the API, which takes the key of the fake one.
func overHTTP(access string) (agent.LLM, error) { return openai.New(access, openaitest.Key), nil }

// The assistant answers its owner with the LLM the node is configured for,
// calls tools on the way and reports every tool call when it starts and ends.
func TestAsk(t *testing.T) {
	ping := agent.NewTool("ping", "", nil, func(_ context.Context, args struct {
		Target string `json:"target"`
	}) (string, error) {
		return "pong: " + args.Target, nil
	})
	cfg := config.Config{Access: openaitest.NewServer(t), Model: "gpt-4o", Name: "me", NodeID: config.NewID()}
	a := New(func() (config.Config, error) { return cfg, nil }, Builder{
		LLM:   overHTTP,
		Tools: func() []agent.Tool { return []agent.Tool{ping} },
	}, discard)
	if err := a.Ready(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var steps []Step
	observe := func(s Step) { steps = append(steps, s) }

	got, err := a.Ask(ctx, "chat-1", "hello", observe)
	if err != nil || got != "[gpt-4o] turns=1 last=hello" || len(steps) != 0 {
		t.Fatalf("got %q, %v with steps %+v", got, err, steps)
	}

	got, err = a.Ask(ctx, "chat-1", `!ping {"target":"world"}`, observe)
	if err != nil || got != "[gpt-4o] turns=5 last=pong: world" {
		t.Fatalf("got %q, %v", got, err)
	}
	if len(steps) != 2 || steps[0].ID == "" || steps[1].ID != steps[0].ID {
		t.Fatalf("direct call IDs: %+v", steps)
	}
	wantArgs := `{"target":"world"}`
	if steps[0].Tool != "ping" || string(steps[0].Args) != wantArgs || steps[0].Done ||
		steps[1].Tool != "ping" || string(steps[1].Args) != wantArgs || !steps[1].Done {
		t.Fatalf("steps %+v", steps)
	}

	// Nobody has to watch.
	if got, err := a.Ask(ctx, "chat-3", `!ping {"target":"again"}`, nil); err != nil || got != "[gpt-4o] turns=3 last=pong: again" {
		t.Fatalf("unobserved: %q, %v", got, err)
	}
}

// A node that cannot answer says why, and asks nobody.
func TestAskUnconfigured(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServer(t), Model: "gpt-4o", Name: "me"}
	var failed error
	built := 0
	a := New(func() (config.Config, error) { return cfg, failed }, Builder{
		LLM:   func(access string) (agent.LLM, error) { built++; return overHTTP(access) },
		Tools: func() []agent.Tool { return nil },
	}, discard)
	ctx := context.Background()

	failed = errTest
	if err := a.Ready(); !errors.Is(err, errTest) {
		t.Fatalf("Ready with a configuration that cannot be read: %v", err)
	}
	if got, err := a.Ask(ctx, "chat", "hello", nil); !errors.Is(err, errTest) || got != "" {
		t.Fatalf("Ask with a configuration that cannot be read: %q, %v", got, err)
	}

	failed = nil
	for field, clear := range map[string]func(*config.Config){
		"access": func(c *config.Config) { c.Access = "" },
		"model":  func(c *config.Config) { c.Model = "" },
		"name":   func(c *config.Config) { c.Name = "" },
	} {
		complete := cfg
		clear(&cfg)
		if err := a.Ready(); !errors.Is(err, config.ErrIncomplete) {
			t.Errorf("Ready without %s: %v", field, err)
		}
		if got, err := a.Ask(ctx, "chat", "hello", nil); !errors.Is(err, config.ErrIncomplete) || got != "" {
			t.Errorf("Ask without %s: %q, %v", field, got, err)
		}
		cfg = complete
	}
	if built != 0 {
		t.Fatalf("%d agents were built for a node that is not set up", built)
	}

	if got, err := a.Ask(ctx, "chat", "hello", nil); err != nil || got != "[gpt-4o] turns=1 last=hello" {
		t.Fatalf("set up: %q, %v", got, err)
	}
}

// An access whose model cannot be had, as when its provider is turned off,
// is why the node cannot answer.
func TestAskWithoutTheModelOfTheAccess(t *testing.T) {
	cfg := config.Config{Access: "gone", Model: "m", Name: "me"}
	b := Builder{
		LLM: func(access string) (agent.LLM, error) {
			return nil, fmt.Errorf("access %q: its provider is not part of this ouro", access)
		},
		Tools: func() []agent.Tool { return nil },
	}
	a := New(func() (config.Config, error) { return cfg, nil }, b, discard)
	if got, err := a.Ask(context.Background(), "chat", "hello", nil); err == nil || got != "" || !strings.Contains(err.Error(), `access "gone": its provider is not part of this ouro`) {
		t.Fatalf("Ask = %q, %v", got, err)
	}
}

// The assistant remembers its conversations as long as the node is configured
// the same, and is built anew for whatever changes of what it is built from.
func TestAskRemembersAlsoWhenConfiguredAnew(t *testing.T) {
	first, second := openaitest.NewServerWithKey(t, ""), openaitest.NewServerWithKey(t, "")
	cfg := config.Config{Access: first, Model: "gpt-4o", Name: "me", NodeID: config.NewID()}
	built := 0
	var access string
	known := &accesses{rev: "1"}
	echoTool := agent.NewTool("echo", "", nil, func(context.Context, struct{}) (string, error) { return "echo", nil })
	pingTool := agent.NewTool("ping", "", nil, func(context.Context, struct{}) (string, error) { return "pong", nil })
	a := New(func() (config.Config, error) { return cfg, nil }, Builder{
		LLM:      func(id string) (agent.LLM, error) { built++; access = id; return overHTTP(id) },
		Accesses: known,
		Tools:    func() []agent.Tool { return []agent.Tool{echoTool, pingTool} },
	}, discard)
	// What the LLM thought in a conversation, to see what becomes of it.
	thought := func() string {
		for _, m := range a.memory.Conversation("thinking") {
			if m.Reasoning != "" {
				return m.Reasoning
			}
		}
		return ""
	}
	a.memory.Restore("thinking", []openai.Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "ho", Reasoning: "hm", ReasoningField: "reasoning"}})
	ctx := context.Background()
	// next asks in the conversation chat, which goes on with every agent.
	asked := 0
	next := func() {
		t.Helper()
		asked++
		got, err := a.Ask(ctx, "chat", "hello", nil)
		if suffix := fmt.Sprintf(" turns=%d last=hello", 2*asked-1); err != nil || !strings.HasSuffix(got, suffix) {
			t.Fatalf("got %q, %v, want it to end with %q", got, err, suffix)
		}
	}

	next()
	next()
	// What does not concern the agent leaves it alone.
	cfg.Description = "a note about this node"
	if err := a.Ready(); err != nil {
		t.Fatal(err)
	}
	next()
	if built != 1 || access != first {
		t.Fatalf("built %d agents, the last with %q", built, access)
	}

	changes := []struct {
		what   string
		change func(*config.Config)
	}{
		// The owner signed in to the access anew, as with another key.
		{"login", func(*config.Config) { known.rev = "2" }},
		{"model", func(c *config.Config) { c.Model = "gpt-4o-mini" }},
		{"name", func(c *config.Config) { c.Name = "you" }},
		{"id of the node", func(c *config.Config) { c.NodeID = config.NewID() }},
		{"settings of a tool", func(c *config.Config) {
			c.Tools = &config.Tools{H2A: []config.Entry{{Tool: "echo", Settings: json.RawMessage(`{}`)}}}
		}},
		{"tools of the owner", func(c *config.Config) { c.Tools = &config.Tools{H2A: config.Named("echo")} }},
	}
	for i, tt := range changes {
		tt.change(&cfg)
		if err := a.Ready(); err != nil {
			t.Fatalf("new %s: %v", tt.what, err)
		}
		if built != i+2 {
			t.Fatalf("new %s: %d agents built, want %d", tt.what, built, i+2)
		}
		// The new agent knows the conversation of the one before.
		next()
		next()
		if built != i+2 {
			t.Fatalf("new %s: %d agents built for one configuration", tt.what, built)
		}
	}
	// All of that was the same access: what the LLM thought is still there.
	if access != first || thought() != "hm" {
		t.Fatalf("the last agent answers with %q, thoughts %q", access, thought())
	}
	// Another access is another provider: the conversation goes on there,
	// without what the LLM of the one before thought.
	cfg.Access = second
	next()
	if built != len(changes)+2 || access != second || thought() != "" {
		t.Fatalf("another access: %d agents, the last with %q, thoughts %q", built, access, thought())
	}
	if kept := a.memory.Conversation("thinking"); len(kept) != 2 || kept[1].Content != "ho" {
		t.Fatalf("the conversation did not stay: %+v", kept)
	}

	// The new agent is the one that is asked: it has the new model, name and tools.
	got, err := a.Ask(ctx, "other", "?system", nil)
	if err != nil || !strings.HasPrefix(got, `You are "you", the personal agent`) || !strings.Contains(got, ownerStyle+" Today is ") {
		t.Fatalf("prompt: %q, %v", got, err)
	}
	if got, err := a.Ask(ctx, "other", "!ping {}", nil); err != nil || got != "[gpt-4o-mini] turns=3 last=!ping {}" {
		t.Fatalf("without ping: %q, %v", got, err)
	}

	// A configuration that is wrong does not replace the agent by nothing...
	cfg.Tools = &config.Tools{H2A: config.Named("nope")}
	if got, err := a.Ask(ctx, "chat", "hello", nil); err == nil || got != "" || !strings.Contains(err.Error(), `tools.h2a: unknown tool "nope"`) {
		t.Fatalf("unknown tool: %q, %v", got, err)
	}
	// ...and the conversation goes on when the mistake is undone.
	cfg.Tools = &config.Tools{H2A: config.Named("echo")}
	next()
}

// The prompt of the owner's agent says how to use the tools it has.
func TestOwnerPromptFollowsTheTools(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServerWithKey(t, ""), Model: "gpt-4o", Name: "me"}
	plain := agent.NewTool("plain", "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	file := agent.NewTool("edit", "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	search := agent.NewTool(toolSearch, "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	bash := agent.NewTool(ToolBash, "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	a := New(func() (config.Config, error) { return cfg, nil }, Builder{
		LLM: overHTTP,
		Tools: func() []agent.Tool {
			return []agent.Tool{plain, file, search, bash}
		},
	}, discard)
	day := time.Date(2026, 10, 10, 23, 59, 0, 0, time.UTC)
	old := now
	now = func() time.Time { return day }
	t.Cleanup(func() { now = old })
	start := `You are "me", the personal agent of the owner of this Ouroboros node. ` + validationHint + researchHint + approvalHint + mandateHint
	end := ownerStyle + " Today is Saturday, 10 October 2026; this machine runs " + runtime.GOOS + "/" + runtime.GOARCH + "."
	for _, tt := range []struct {
		tools []config.Entry
		want  string
	}{
		{config.Named(), start + end},
		{config.Named("plain"), start + end},
		{config.Named("edit"), start + filesHint + workHint + end},
		{config.Named("search"), start + filesHint + workHint + end},
		{config.Named(ToolBash), start + workHint + bashHint + end},
		{config.Named("edit", ToolBash), start + filesHint + workHint + bashHint + exploreHint + end},
		{config.Named(toolSearch, ToolBash), start + filesHint + workHint + bashHint + exploreHint + end},
		{config.Named(ToolUserQuestion), start + questionHint + end},
		{config.Named(ToolDelegate), start + delegateHint + end},
		{config.Named("*"), start + filesHint + workHint + bashHint + exploreHint + questionHint + delegateHint + end},
	} {
		cfg.Tools = &config.Tools{H2A: tt.tools}
		got, err := a.Ask(context.Background(), "chat", "?system", nil)
		if err != nil || got != tt.want {
			t.Errorf("with %s: %v\n got %q\nwant %q", tt.tools, err, got, tt.want)
		}
		// Check the workflow independently of workHint, so removing the
		// rule cannot silently change both the prompt and its expectation.
		wantWorkflow := slices.ContainsFunc(tt.tools, func(e config.Entry) bool {
			return e.Tool == "edit" || e.Tool == toolSearch || e.Tool == ToolBash || e.Tool == "*"
		})
		// The bash rule hangs on bash alone, not on the workflow rules:
		// an agent without bash has no commands of its own to batch.
		wantBash := slices.ContainsFunc(tt.tools, func(e config.Entry) bool {
			return e.Tool == ToolBash || e.Tool == "*"
		})
		// The search rule hangs on both kinds of tools: it is about choosing
		// one broad search over a row of narrow ones.
		wantExplore := wantBash && slices.ContainsFunc(tt.tools, func(e config.Entry) bool {
			return e.Tool == "*" || slices.Contains(fileTools, e.Tool)
		})
		bashRule := "When bash is what answers a question (what the tools for files cannot do), put the commands it takes, such as grep, sed and git, into one call, joined with `;` as the shell takes them, rather than one call for each small search. The exit status is that of the last command, so read the output of each, not only the status of the call."
		if strings.Contains(got, bashRule) != wantBash {
			t.Errorf("with %s: bash rule present = %v, want %v", tt.tools, strings.Contains(got, bashRule), wantBash)
		}
		if strings.Contains(got, codeSearchRule) != wantExplore {
			t.Errorf("with %s: code search rule present = %v, want %v", tt.tools, strings.Contains(got, codeSearchRule), wantExplore)
		}
		if edits := "Change files with edit and write, not with scripts of python3, sed or a heredoc"; strings.Contains(got, edits) != wantExplore {
			t.Errorf("with %s: edit rule present = %v, want %v", tt.tools, strings.Contains(got, edits), wantExplore)
		}
		// Independent calls belong in one round, which is the workflow's own
		// way of not waiting for one round after another.
		if parallel := "Independent tool calls go in one round, not only for research:"; strings.Contains(got, parallel) != wantWorkflow {
			t.Errorf("with %s: parallel tool call rule present = %v, want %v", tt.tools, strings.Contains(got, parallel), wantWorkflow)
		}
		workflow := "Apply the changes you have already identified together before reading or searching unchanged files again, or starting tests or a build, " +
			"unless you still need information to make those changes safely."
		if strings.Contains(got, workflow) != wantWorkflow {
			t.Errorf("with %s: workflow rule present = %v, want %v", tt.tools, strings.Contains(got, workflow), wantWorkflow)
		}
		for _, research := range []string{
			"For research, batch related read and search calls whose inputs you already know together: each call on its own costs a round of the answer.",
			"For extensive code analysis, first search for function and declaration overviews in the relevant files, then read only the sections needed for the question, using offset and limit.",
			"Read coherent sections large enough to answer the current question, within tool output limits.",
			"Keep the combined output of each batch, including search results and continuation notes, safely below the output budget; a per-call page limit does not bound the batch.",
			"Reuse findings already returned instead of rereading unchanged sections, unless a specific gap or change requires it.",
			"Split the work when a result is needed to choose the next access or the combined output would be too large.",
		} {
			if strings.Contains(got, research) != wantWorkflow {
				t.Errorf("with %s: research rule %q present = %v, want %v", tt.tools, research, strings.Contains(got, research), wantWorkflow)
			}
		}
		for _, verification := range []string{
			`For pure verification requests ("just check and report"), do not mount a verification battle: ` +
				"long or repeated test runs and coverage or mutation checks rarely add to what the report says.",
			"When the check is about open issues, fetch them all in one gh issue list --json number,title,body and check each issue with a targeted code search.",
		} {
			if strings.Contains(got, verification) != wantWorkflow {
				t.Errorf("with %s: verification rule %q present = %v, want %v", tt.tools, verification, strings.Contains(got, verification), wantWorkflow)
			}
		}
		for _, diagnosis := range []string{
			"When the user asks why ouro itself hung, was slow, or failed, investigate with your available tools before answering:",
			"check accessible logs and the affected tool code where available, without waiting for the user to ask you to investigate.",
			"Distinguish what the evidence establishes from hypotheses; if access or missing evidence prevents a diagnosis, say what you checked and what remains unknown,",
			"rather than stopping at an unverified guess.",
			"find the cause in the code or the log and explain it: confirming that things work now does not answer it.",
			"read that part of the conversation with history_read first, rather than searching the code again.",
			"evidence from the source suffices, and at most one archived session is read as an example.",
		} {
			if strings.Contains(got, diagnosis) != wantWorkflow {
				t.Errorf("with %s: diagnostic rule %q present = %v, want %v", tt.tools, diagnosis, strings.Contains(got, diagnosis), wantWorkflow)
			}
		}
	}
	// The day the prompt names is the one it is: the agent is built anew
	// when it is over.
	day = day.Add(time.Minute)
	if got, err := a.Ask(context.Background(), "chat", "?system", nil); err != nil || !strings.Contains(got, " Today is Sunday, 11 October 2026;") {
		t.Errorf("the day after: %q, %v", got, err)
	}
	if strings.Join(fileTools, ",") != "read,write,edit,list,delete,search" {
		t.Errorf("the tools for files: %v", fileTools)
	}
}

// A question is not a mandate: the instructions of the owner's agent say to
// answer or discuss it instead of implementing it, to wait for a yes before
// what cannot be cheaply undone, and that a merge needs an explicit yes.
func TestQuestionIsNotAMandate(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServerWithKey(t, ""), Model: "gpt-4o", Name: "me"}
	edit := agent.NewTool("edit", "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	b := Builder{LLM: overHTTP, Tools: func() []agent.Tool { return []agent.Tool{edit} }}
	a := New(func() (config.Config, error) { return cfg, nil }, b, discard)
	cfg.Tools = &config.Tools{H2A: config.Named("edit")}
	got, err := a.Ask(context.Background(), "chat", "?system", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		"A question is not a task",
		"answer it or discuss it, and change nothing",
		"a merge needs an explicit yes from the user",
		"nothing runs in the background either",
	} {
		if !strings.Contains(got, rule) {
			t.Errorf("the prompt does not say %q:\n%s", rule, got)
		}
	}
}

// A helper follows its tools: it reads files with the tools for files when
// it has both kinds, and it batches the commands of a question when it has
// bash.
func TestHelperPromptFollowsTheTools(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServerWithKey(t, ""), Model: "gpt-4o", Name: "me"}
	read := agent.NewTool("read", "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	bash := agent.NewTool(ToolBash, "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	b := Builder{LLM: overHTTP}
	for _, tt := range []struct {
		tools       []agent.Tool
		wantExplore bool
		wantBash    bool
	}{
		{[]agent.Tool{read}, false, false},
		{[]agent.Tool{bash}, false, true},
		{[]agent.Tool{read, bash}, true, true},
	} {
		helper, err := threadHelper(b, cfg, tt.tools)
		if err != nil {
			t.Fatal(err)
		}
		prompt, _ := helper.Prompt()
		if got := strings.Contains(prompt, exploreHint); got != tt.wantExplore {
			t.Errorf("with %s: explore rule present = %v, want %v", names(tt.tools), got, tt.wantExplore)
		}
		if got := strings.Contains(prompt, codeSearchRule); got != tt.wantExplore {
			t.Errorf("with %s: code search rule present = %v, want %v", names(tt.tools), got, tt.wantExplore)
		}
		if got := strings.Contains(prompt, bashHint); got != tt.wantBash {
			t.Errorf("with %s: bash rule present = %v, want %v", names(tt.tools), got, tt.wantBash)
		}
	}
}

// An agent with a workspace is told where it works, and that what the user
// works on is elsewhere; one without is told nothing of it.
func TestPromptNamesTheWorkspace(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServerWithKey(t, ""), Model: "gpt-4o", Name: "me"}
	load := func() (config.Config, error) { return cfg, nil }
	b := Builder{LLM: overHTTP, Tools: func() []agent.Tool { return nil }, Workspace: "/work/me"}
	want := " You work in /work/me, a directory of your own: your commands start there unless they name a directory or this conversation selects a project directory." +
		" Keep temporary files and helper scripts in your own workspace, not in the project. When no project is selected and the user names no path, find it or ask."
	if got, err := New(load, b, discard).Ask(context.Background(), "chat", "?system", nil); err != nil || !strings.HasSuffix(got, want) {
		t.Errorf("with a workspace: %q, %v", got, err)
	}
	b.Workspace = ""
	if got, err := New(load, b, discard).Ask(context.Background(), "chat", "?system", nil); err != nil || strings.Contains(got, "You work in") {
		t.Errorf("without a workspace: %q, %v", got, err)
	}
}

// Once a call ended, the owner is shown how long it took, or the first line
// of why it failed, cut where a character begins.
func TestHowItEnded(t *testing.T) {
	long := strings.Repeat("a", 119) + "äb"
	tests := []struct {
		name string
		step Step
		want string
	}{
		{"running", Step{Took: time.Second}, ""},
		{"done", Step{Done: true, Took: 1234567 * time.Microsecond}, "✓ 1.235s"},
		{"failed", Step{Done: true, Err: errors.New("no node \"luna\"\nsee: ouro list")}, `✗ no node "luna"`},
		{"empty first line", Step{Done: true, Err: errors.New("\nsee: ouro list")}, "✗ "},
		{"carriage return", Step{Done: true, Err: errors.New("a\rb")}, `✗ a\rb`},
		{"120 bytes", Step{Done: true, Err: errors.New(strings.Repeat("a", 120))}, "✗ " + strings.Repeat("a", 120)},
		{"cut in a character", Step{Done: true, Err: errors.New(long)}, "✗ " + strings.Repeat("a", 119) + "…"},
		{"cut after a character", Step{Done: true, Err: errors.New("ä" + long)}, "✗ ä" + strings.Repeat("a", 118) + "…"},
		{"remark", Step{Done: true, Took: time.Second, Remark: long + "\nmore"}, "✓ 1s · " + long},
		{"remark of a failed call", Step{Done: true, Err: errors.New("no"), Remark: "said"}, "✗ no"},
	}
	for _, tt := range tests {
		if got := HowItEnded(tt.step); got != tt.want {
			t.Errorf("%s: HowItEnded = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// discard is a log that is not kept.
func discard(string, ...any) {}
