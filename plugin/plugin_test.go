package plugin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"ouroboros/internal/agent"
	"ouroboros/internal/kernel"
	"ouroboros/internal/openai"
	"ouroboros/plugin"
)

type word string

// callOnce asks for the tool "conversation" and answers with its result.
type callOnce struct{}

func (callOnce) Complete(_ context.Context, _ string, msgs []openai.Message, _ []openai.Tool) (openai.Message, error) {
	if last := msgs[len(msgs)-1]; last.Role == "tool" {
		return openai.Message{Content: last.Content}, nil
	}
	return openai.Message{ToolCalls: []openai.ToolCall{{ID: "1", Function: openai.FunctionCall{Name: "conversation", Arguments: "{}"}}}}, nil
}

// seeing asks for the tool "conversation" and answers with its result and
// the pictures that came with it.
type seeing struct{}

func (seeing) Complete(ctx context.Context, model string, msgs []openai.Message, tools []openai.Tool) (openai.Message, error) {
	if last := msgs[len(msgs)-1]; last.Role == "tool" {
		types := make([]string, len(last.Images))
		for i, image := range last.Images {
			types[i] = image.Type
		}
		return openai.Message{Content: fmt.Sprintf("%s, %d picture %s", last.Content, len(last.Images), strings.Join(types, " "))}, nil
	}
	return callOnce{}.Complete(ctx, model, msgs, tools)
}

// A plugin declares what it needs in the struct its start function takes and
// what it provides in the one it returns; it is started after its provider.
func TestPluginsNeedAndProvide(t *testing.T) {
	var ctx *plugin.Context
	user := plugin.New("user", func(c *plugin.Context, n struct{ Word word }) error {
		ctx = c
		plugin.Add(c, n.Word+"!")
		return nil
	})
	provider := plugin.NewService("provider", func(c *plugin.Context, _ struct{}) (struct{ Word word }, error) {
		plugin.Add(c, word("first"))
		return struct{ Word word }{"hello"}, nil
	})
	k := kernel.New()
	if err := k.Start(user, provider); err != nil {
		t.Fatal(err)
	}
	if got := plugin.All[word](ctx); !slices.Equal(got, []word{"first", "hello!"}) {
		t.Fatalf("items %v", got)
	}

	boom := errors.New("boom")
	failing := plugin.New("failing", func(*plugin.Context, struct{}) error { return boom })
	if err := kernel.New().Start(failing); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if err := kernel.New().Start(plugin.New[struct{}]("empty", nil)); err == nil {
		t.Fatal("a plugin without a start function should fail")
	}
	if err := kernel.New().Start(user); err == nil || !strings.Contains(err.Error(), "plugin user needs plugin_test.word, which no plugin provides") {
		t.Fatalf("got %v", err)
	}
}

func TestConsole(t *testing.T) {
	var out bytes.Buffer
	c := plugin.NewConsole(plugin.Terminal{In: strings.NewReader("  one \n\nlast"), Out: &out, Interactive: true})
	if !c.Interactive || c.Out != &out {
		t.Fatalf("console %+v", c)
	}
	if got, err := c.ReadLine(); err != nil || got != "one" {
		t.Fatalf("got %q, %v", got, err)
	}
	if got, err := c.Prompt("name: ", "default"); err != nil || got != "default" || out.String() != "name: " {
		t.Fatalf("got %q, %v, printed %q", got, err, out.String())
	}
	// Without a way to hide it, a secret is read like any line; the last
	// line needs no line break.
	if got, err := c.ReadSecret("key: "); err != nil || got != "last" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := c.ReadLine(); err != io.EOF {
		t.Fatalf("at the end of the input: %v", err)
	}

	c = plugin.NewConsole(plugin.Terminal{In: strings.NewReader(""), Out: &out, ReadSecret: func(prompt string) (string, error) {
		return "hidden " + prompt, nil
	}})
	if got, err := c.ReadSecret("key"); err != nil || got != "hidden key" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestConverse(t *testing.T) {
	var out bytes.Buffer
	c := plugin.NewConsole(plugin.Terminal{In: strings.NewReader("hi\n\nfail\n"), Out: &out})
	err := c.Converse("talking", func(line string) (string, error) {
		if line == "fail" {
			return "", errors.New("no answer")
		}
		return "you said " + line, nil
	})
	want := "talking (Ctrl-D to quit)\n› you said hi\n\n› › ✗ no answer\n\n› \n"
	if err != nil || out.String() != want {
		t.Fatalf("got %q, %v", out.String(), err)
	}

	broken := errors.New("broken")
	c = plugin.NewConsole(plugin.Terminal{In: iotest.ErrReader(broken), Out: io.Discard})
	if err := c.Converse("talking", nil); !errors.Is(err, broken) {
		t.Fatalf("input that cannot be read: %v", err)
	}
}

func TestContributions(t *testing.T) {
	tool := plugin.NewTool("shout", "Returns the text in capitals.", []plugin.Param{{Name: "text"}},
		func(_ context.Context, args struct {
			Text string `json:"text"`
		}) (string, error) {
			return strings.ToUpper(args.Text), nil
		})
	if got, err := tool.Run(context.Background(), json.RawMessage(`{"text":"hi"}`)); err != nil || got != "HI" || tool.Name != "shout" {
		t.Fatalf("tool %+v: %q, %v", tool, got, err)
	}

	ctx := context.Background()
	if id := plugin.ContextID(ctx); id != "" {
		t.Fatalf("outside an answer the conversation is %q", id)
	}
	conversation := plugin.NewTool("conversation", "", nil, func(ctx context.Context, _ struct{}) (string, error) {
		return plugin.ContextID(ctx), nil
	})
	if got, _ := agent.New(callOnce{}, "m", "s", conversation).Respond(ctx, "c-1", "hi"); got != "c-1" {
		t.Fatalf("the conversation of a tool: %q", got)
	}
	// A tool shows the LLM pictures and the owner a remark on its call, which
	// go nowhere outside of one.
	if plugin.ShowImage(ctx, plugin.Image{Type: "image/png", Data: []byte("png")}) || plugin.Remark(ctx, "shown") {
		t.Fatal("shown outside of a call of a tool")
	}
	// Outside of a call of a tool there are no pictures of the user either.
	if images := plugin.InputImages(ctx); images != nil {
		t.Fatalf("pictures outside of a call of a tool: %v", images)
	}
	showing := plugin.NewTool("conversation", "", nil, func(ctx context.Context, _ struct{}) (string, error) {
		return fmt.Sprint(plugin.ShowImage(ctx, plugin.Image{Type: "image/png", Data: []byte("png")}), plugin.Remark(ctx, "640×480")), nil
	})
	var remark string
	got, _ := agent.New(seeing{}, "m", "s", showing).Run(ctx, "c-2", "hi", agent.Observer{Step: func(s agent.Step) { remark = s.Remark }})
	if got != "true true, 1 picture image/png" || remark != "640×480" {
		t.Fatalf("shown %q, remark %q", got, remark)
	}
	if a, b := plugin.NewID(), plugin.NewID(); a == b || len(a) != 36 {
		t.Fatalf("IDs %q, %q", a, b)
	}
}
