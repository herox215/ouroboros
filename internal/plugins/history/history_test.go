package history_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ouroboros/internal/assistant"
	"ouroboros/internal/cli"
	"ouroboros/internal/cli/clitest"
	"ouroboros/internal/config"
	"ouroboros/internal/history"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/plugin"
)

// call is the message that makes the fake LLM call a tool.
func call(tool string, args map[string]any) string {
	b, _ := json.Marshal(args)
	return "!" + tool + " " + string(b)
}

func ask(t *testing.T, s cli.Settings, conv string, msgs ...string) (string, error) {
	t.Helper()
	k := kernel.New()
	if err := k.Start(cli.Plugins(s, cli.Terminal{})...); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	a, ok := kernel.Service[*assistant.Assistant](k)
	if !ok {
		t.Fatal("no assistant service")
	}
	var out strings.Builder
	for _, msg := range msgs {
		reply, err := a.Ask(context.Background(), conv, msg, nil)
		if err != nil {
			return out.String(), err
		}
		out.WriteString(reply)
		out.WriteByte('\n')
	}
	return out.String(), nil
}

// logged is what the log of the node of home has.
func logged(t *testing.T, dir string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "ouro.log"))
	return string(b)
}

// archived is what the archive of the node of dir holds, the latest first.
func archived(t *testing.T, dir string) []history.Entry {
	t.Helper()
	entries, err := history.Open(home.Dir(dir).History()).List()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// The agent of the owner finds what was said before in this conversation and
// in earlier ones. There is no command for the archive: the owner deletes in
// the sessions of the terminal UI.
func TestOwner(t *testing.T) {
	s := clitest.Settings(t)
	if err := config.Save(s.Home, clitest.NodeConfig(s)); err != nil {
		t.Fatal(err)
	}
	if _, err := clitest.Run(t, s, "", "history"); err == nil {
		t.Fatal("ouro history should be no command")
	}
	if _, err := ask(t, s, "first", "the roof is red"); err != nil {
		t.Fatal(err)
	}

	out, err := ask(t, s, "second",
		"the garden is green",
		call("history_search", map[string]any{"query": "GARDEN"}),
		call("history_search", map[string]any{"query": "roof"}),
		call("history_search", map[string]any{"query": "roof", "scope": "all"}),
		call("history_search", map[string]any{"query": "roof", "scope": "everywhere"}),
		call("history_sessions", nil),
		call("history_read", map[string]any{"from": 1, "count": 1}),
		call("history_read", map[string]any{"from": 1, "count": 1, "offset": 1}),
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"#1 user: the garden is green\n",
		`last=no record of this conversation contains "roof"`,
		"#1 user: the roof is red\n", "#2 assistant: [gpt-4o] turns=1 last=the roof is red\n[6 hits in 2 conversations]", // the search before is archived too
		`error: scope is current or all, not "everywhere"`,
		`(this conversation) · started `, ` · "the roof is red"`, "[2 sessions]",
		"· user\nthe garden is green\n[records 1 to 1 of ",
		"last=1 · answer 1 · ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	log := logged(t, s.Home)
	for _, want := range []string{
		"history_search for the owner, scope current: 2 hits\n", "history_search for the owner, scope all: 6 hits\n",
		"history_sessions for the owner: 2 sessions\n", "history_read for the owner, scope current\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q", want)
		}
	}
	if strings.Contains(log, "is red\n") || strings.Contains(log, "hits\" ") {
		t.Errorf("the log has what was found:\n%s", log)
	}

	// Another session named, and one that is none.
	entries := archived(t, s.Home)
	if len(entries) != 2 || !strings.HasPrefix(entries[1].ID, "owner/") || entries[1].Title != "the roof is red" {
		t.Fatalf("history: %+v", entries)
	}
	session := strings.TrimPrefix(entries[1].ID, "owner/")
	out, _ = ask(t, s, "third", call("history_read", map[string]any{"session": session}))
	if !strings.Contains(out, "the roof is red\n") {
		t.Errorf("read another session: %q", out)
	}
	if out, _ = ask(t, s, "fourth", call("history_read", map[string]any{"session": "../x"})); !strings.Contains(out, "error: there is no session") {
		t.Errorf("read no session: %q", out)
	}
	if out, _ = ask(t, s, "fifth", call("history_read", map[string]any{"from": "one"})); !strings.Contains(out, `error: history_read: invalid arguments: "from" is a whole number, not a string`) {
		t.Errorf("invalid arguments: %q", out)
	}
	if !strings.Contains(logged(t, s.Home), "history_read for the owner, scope a named session, failed: there is no session") {
		t.Error("a failed call is not logged")
	}
}

// An archive that cannot be written leaves the answer as it is and is
// logged as the diagnostic of the node, which archives with or without the
// plugin.
func TestArchiveFails(t *testing.T) {
	s := clitest.Settings(t)
	config.Save(s.Home, clitest.NodeConfig(s))
	os.WriteFile(home.Dir(s.Home).History(), nil, 0o600)
	out, err := ask(t, s, "c1", "hello")
	if err != nil || !strings.Contains(out, "last=hello") {
		t.Fatalf("answer: %q, %v", out, err)
	}
	if !strings.Contains(logged(t, s.Home), " plugin archive after failed: ") {
		t.Errorf("not logged:\n%s", logged(t, s.Home))
	}
	if out, _ := ask(t, s, "c2", call("history_sessions", nil)); !strings.Contains(out, "error: ") {
		t.Errorf("sessions: %q", out)
	}
	if !strings.Contains(logged(t, s.Home), "history_sessions for the owner: 0 sessions, failed: ") {
		t.Error("a failed listing is not logged")
	}
}

// What the owner is shown of the calls.
func TestToolViews(t *testing.T) {
	var ctx *plugin.Context
	spy := plugin.New("spy", func(c *plugin.Context, _ struct{}) error { ctx = c; return nil })
	clitest.NewApp(t, clitest.Settings(t), "", spy)
	for tool, want := range map[string]string{"history_search": "searching the history", "history_read": "reading the history", "history_sessions": "listing the history"} {
		if got := plugin.ToolLine(ctx, plugin.Step{Tool: tool}); got != want {
			t.Errorf("%s: %q", tool, got)
		}
	}
}
