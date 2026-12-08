package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/agent"
	"ouroboros/internal/config"
	"ouroboros/internal/openai"
	"ouroboros/internal/openai/openaitest"
)

var errTest = errors.New("test error")

type promptLLM struct{}

func (promptLLM) Complete(_ context.Context, _ string, msgs []openai.Message, tools []openai.Tool) (openai.Message, error) {
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Function.Name
	}
	return openai.Message{Content: msgs[0].Content + "\ntools: " + strings.Join(names, ",")}, nil
}

func names(tools []agent.Tool) string {
	var s []string
	for _, t := range tools {
		s = append(s, t.Name)
	}
	return strings.Join(s, ",")
}

func TestPick(t *testing.T) {
	noop := func(context.Context, struct{}) (string, error) { return "", nil }
	all := []agent.Tool{
		agent.NewTool("read", "", nil, noop),
		agent.NewTool("edit", "", nil, noop),
		agent.NewTool("bash", "", nil, noop),
	}
	tests := []struct {
		allowed []config.Entry
		want    string
	}{
		{nil, ""},
		{config.Named(), ""},
		{config.Named(config.AllTools), "read,edit,bash"},
		{config.Named("edit"), "edit"},
		{config.Named("edit", "read"), "read,edit"},
		{config.Named(config.AllTools, "edit"), "read,edit,bash"},
	}
	for _, tt := range tests {
		got, err := pick(all, tt.allowed)
		if err != nil || names(got) != tt.want {
			t.Errorf("pick(%v) = %q, %v", tt.allowed, names(got), err)
		}
	}
	// A typo must not silently take a tool away.
	if _, err := pick(all, config.Named("edits")); err == nil || !strings.Contains(err.Error(), `"edits"`) {
		t.Fatalf("unknown tool: %v", err)
	}
}

// An entry with settings configures its tool, next to "*" as well. A tool
// that takes none, a tool that is listed twice and settings for every tool at
// once are errors.
func TestPickWithSettings(t *testing.T) {
	type settings struct {
		Greeting string `json:"greeting"`
	}
	greet := agent.Configurable(agent.Tool{Name: "greet"}, func(s settings) (agent.RunFunc, error) {
		return func(context.Context, json.RawMessage) (string, error) { return s.Greeting + "!", nil }, nil
	})
	plain := agent.NewTool("plain", "", nil, func(context.Context, struct{}) (string, error) { return "plain", nil })
	all := []agent.Tool{plain, greet}
	with := func(tool, settings string) config.Entry {
		return config.Entry{Tool: tool, Settings: json.RawMessage(settings)}
	}

	for _, tt := range []struct {
		allowed []config.Entry
		names   string
		says    string
	}{
		{config.Named("*"), "plain,greet", "!"},
		{config.Named("greet"), "greet", "!"},
		{[]config.Entry{with("greet", `{"greeting": "hi"}`)}, "greet", "hi!"},
		{[]config.Entry{{Tool: "*"}, with("greet", `{"greeting": "hi"}`)}, "plain,greet", "hi!"},
		{[]config.Entry{with("greet", `{"greeting": "hi"}`), {Tool: "*"}}, "plain,greet", "hi!"},
		{[]config.Entry{with("greet", `{}`), with("plain", `{}`)}, "plain,greet", "!"},
		{[]config.Entry{with("plain", ``)}, "plain", ""},
	} {
		got, err := pick(all, tt.allowed)
		if err != nil || names(got) != tt.names {
			t.Errorf("pick(%s) = %q, %v", tt.allowed, names(got), err)
			continue
		}
		last := got[len(got)-1]
		if says, _ := last.Run(context.Background(), nil); last.Name == "greet" && says != tt.says {
			t.Errorf("pick(%s): greet says %q, want %q", tt.allowed, says, tt.says)
		}
	}

	for _, tt := range []struct {
		allowed []config.Entry
		want    string
	}{
		{[]config.Entry{with("plain", `{"greeting": "hi"}`)}, "the tool plain takes no settings"},
		{[]config.Entry{{Tool: "*"}, with("plain", `{"x": 1}`)}, "the tool plain takes no settings"},
		{[]config.Entry{with("greet", `{"greting": "hi"}`)}, `settings of the tool greet: json: unknown field "greting"`},
		{[]config.Entry{with("greet", `{"greeting": 1}`)}, "settings of the tool greet: json: cannot unmarshal number into Go struct field settings.greeting of type string"},
		{config.Named("greet", "greet"), `the tool "greet" is listed twice`},
		{[]config.Entry{{Tool: "greet"}, with("greet", `{}`)}, `the tool "greet" is listed twice`},
		{config.Named("*", "plain", "*"), `the tool "*" is listed twice`},
		{[]config.Entry{with("*", `{"greeting": "hi"}`)}, `"*" stands for every tool and takes no settings: list the tool they are for`},
		{[]config.Entry{with("*", `{}`)}, `"*" stands for every tool and takes no settings: list the tool they are for`},
		{[]config.Entry{with("nope", `{}`)}, `unknown tool "nope" (there are: plain, greet)`},
		{config.Named(""), `unknown tool "" (there are: plain, greet)`},
	} {
		if got, err := pick(all, tt.allowed); err == nil || err.Error() != tt.want || got != nil {
			t.Errorf("pick(%s) = %q, %v; want %q", tt.allowed, names(got), err, tt.want)
		}
	}
}

func TestUnknownToolFailsEarly(t *testing.T) {
	cfg := config.Config{Access: "http://x", Model: "m", Name: "n"}
	b := Builder{Tools: func() []agent.Tool { return nil }}
	cfg.Tools = &config.Tools{H2A: config.Named("nope")}
	a := New(func() (config.Config, error) { return cfg, nil }, b, discard)
	if err := a.Ready(); err == nil || !strings.Contains(err.Error(), "tools.h2a") {
		t.Fatalf("Ready: %v", err)
	}
}

// The owner picks the tools of the lists from what the plugins contributed,
// the tool that asks the owner and the one that hands tasks to helpers, and
// the tools of the configuration where the node has one.
func TestAvailable(t *testing.T) {
	plain := agent.NewTool("plain", "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	b := Builder{Tools: func() []agent.Tool { return []agent.Tool{plain} }}
	want := "plain," + ToolUserQuestion + "," + ToolDelegate
	if got := names(b.Available()); got != want {
		t.Errorf("without a node: %s, want %s", got, want)
	}
	b = b.WithConfig(func() (config.Config, error) { return config.Config{}, nil }, nil)
	want += "," + toolGetConfig + "," + toolProposeConfig + "," + toolWithdrawConfig
	if got := names(b.Available()); got != want {
		t.Errorf("with a node: %s, want %s", got, want)
	}
}

// A conversation that is forgotten starts anew, and its last answer is no
// answer a message follows up on.
func TestForget(t *testing.T) {
	cfg := config.Config{Access: openaitest.NewServer(t), Model: "gpt-4o", Name: "me"}
	a := New(func() (config.Config, error) { return cfg, nil }, Builder{LLM: overHTTP, Tools: func() []agent.Tool { return nil }}, discard)
	ask := func(want string) {
		t.Helper()
		if got, err := a.Ask(context.Background(), "chat", "hello", nil); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	ask("[gpt-4o] turns=1 last=hello")
	ask("[gpt-4o] turns=3 last=hello")
	a.keep("chat", answered{at: time.Now()})
	a.keep("other", answered{at: time.Now()})
	a.Forget("chat")
	if _, _, ok := a.followed("chat", "?", time.Now()); ok {
		t.Error("a forgotten answer is followed up on")
	}
	if _, _, ok := a.followed("other", "?", time.Now()); !ok {
		t.Error("forgetting one conversation forgot another")
	}
	ask("[gpt-4o] turns=1 last=hello")
}

// A tool the owner picks from is offered as it is: the tools of the
// configuration are no set of unique names.
func TestAvailableListsToolsAsTheyAre(t *testing.T) {
	plain := agent.NewTool("plain", "", nil, func(context.Context, struct{}) (string, error) { return "", nil })
	b := Builder{Tools: func() []agent.Tool { return []agent.Tool{plain, plain} }}
	want := "plain,plain," + ToolUserQuestion + "," + ToolDelegate
	if got := names(b.Available()); got != want {
		t.Errorf("available: %s, want %s", got, want)
	}
}
