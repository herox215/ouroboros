package assistant_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/agent"
	"ouroboros/internal/assistant"
	"ouroboros/internal/cli"
	"ouroboros/internal/cli/clitest"
	"ouroboros/internal/config"
	"ouroboros/internal/credentials"
	"ouroboros/internal/history"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/internal/llm"
	"ouroboros/internal/openai"
	assistantplugin "ouroboros/internal/plugins/assistant"
	"ouroboros/plugin"
)

// askWithPlugins starts the standard plugin stack for s and asks the owner's
// assistant one message.
func askWithPlugins(t *testing.T, s cli.Settings, message string) (string, error) {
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
	return a.Ask(context.Background(), "chat", message, nil)
}

// Statistics are archived with a conversation of the owner, where there are
// any to ask for.
func TestArchivedStatistics(t *testing.T) {
	archive := history.Open(t.TempDir())
	owner := agent.AnswerOutcome{Processing: agent.Processing{Conversation: agent.Conversation{ID: "mine"}}}
	ended := func(id string) history.Record {
		t.Helper()
		records, err := archive.Records(id)
		if err != nil || len(records) == 0 {
			t.Fatalf("%s: %+v, %v", id, records, err)
		}
		return records[len(records)-1]
	}
	plain := assistantplugin.Archived(archive)
	if err := plain.After(context.Background(), owner); err != nil || ended(history.Owner("mine")).Statistics != nil {
		t.Errorf("without statistics: %v, %+v", err, ended(history.Owner("mine")))
	}
	var asked []string
	counted := assistantplugin.Archived(archive, func(id string) history.Statistics {
		asked = append(asked, id)
		return history.Statistics{Context: 42}
	})
	if err := counted.After(context.Background(), owner); err != nil || ended(history.Owner("mine")).Statistics == nil || ended(history.Owner("mine")).Statistics.Context != 42 {
		t.Errorf("with statistics: %v, %+v", err, ended(history.Owner("mine")))
	}
	if strings.Join(asked, ",") != "mine" {
		t.Errorf("statistics were asked for %v", asked)
	}
}

// The owner can take tools away from the own agent, too.
func TestOwnerToolsCanBeRestricted(t *testing.T) {
	s := clitest.Settings(t)
	cfg := clitest.NodeConfig(s)
	cfg.Tools = &config.Tools{H2A: config.Named()}
	config.Save(s.Home, cfg)
	out, err := askWithPlugins(t, s, `!read {"path":"~/private.txt"}`)
	if err != nil || out != `[gpt-4o] turns=1 last=!read {"path":"~/private.txt"}` {
		t.Fatalf("without tools the message is just a message: %q, %v", out, err)
	}

	cfg.Tools = &config.Tools{H2A: config.Named("ask_peers")}
	config.Save(s.Home, cfg)
	if _, err := askWithPlugins(t, s, "hi"); err == nil || !strings.Contains(err.Error(), "tools.h2a") {
		t.Fatalf("a typo should be reported: %v", err)
	}
}

// Direct tools use the owner permissions of the node.
func TestDirectToolsUseTheToolsOfTheNode(t *testing.T) {
	userHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", userHome)
	for name, content := range map[string]string{"share/a.txt": "alpha\n", "share/b.txt": "beta\n", "private.txt": "mine\n"} {
		os.MkdirAll(filepath.Dir(filepath.Join(userHome, name)), 0o755)
		if err := os.WriteFile(filepath.Join(userHome, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	alpha := clitest.Settings(t)
	owner := clitest.NodeConfig(alpha)
	owner.Tools = &config.Tools{Ask: &[]config.Rule{}} // nobody is there to allow a delete
	config.Save(alpha.Home, owner)

	for message, want := range map[string]string{
		`!read {"path":"~/private.txt"}`: "mine\n",
		`!list {"path":"~/share"}`:       "a.txt (6 bytes)\nb.txt (5 bytes)",
	} {
		out, err := askWithPlugins(t, alpha, message)
		if err != nil || out != "[gpt-4o] turns=3 last="+want {
			t.Fatalf("owner %s: %q, %v", message, out, err)
		}
	}

	// Only the direct advertised name deletes; there is no tools namespace.
	for _, message := range []string{`!tools.delete {"path":"~/share/b.txt"}`, `!delete {"path":"~/share/b.txt"}`} {
		out, err := askWithPlugins(t, alpha, message)
		want := "[gpt-4o] turns=1 last=" + message
		if strings.HasPrefix(message, "!delete ") {
			want = "[gpt-4o] turns=3 last=deleted ~/share/b.txt"
		}
		if err != nil || out != want {
			t.Fatalf("owner delete %s: %q, %v", message, out, err)
		}
		_, statErr := os.Stat(filepath.Join(userHome, "share/b.txt"))
		if strings.HasPrefix(message, "!delete ") {
			if !os.IsNotExist(statErr) {
				t.Fatalf("direct delete left file: %v", statErr)
			}
		} else if statErr != nil {
			t.Fatalf("unadvertised name changed file: %v", statErr)
		}
	}
}

// Stopping the node closes the archive the answers went to: no file of it
// stays open. The open files are counted in /proc, so only on Linux; elsewhere
// the node is still started, answered through and stopped.
func TestStopClosesTheArchive(t *testing.T) {
	counted := runtime.GOOS == "linux"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := home.Dir(root)
	k := kernel.New()
	if err := k.Start(assistantplugin.Plugin(dir)); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	builder, ok := kernel.Service[assistant.Builder](k)
	if !ok {
		t.Fatal("no blueprint")
	}
	owner := agent.AnswerOutcome{Processing: agent.Processing{Conversation: agent.Conversation{ID: "mine"}}, Messages: []openai.Message{{Role: "user", Content: "hi"}}}
	if err := builder.AnswerHooks()[0].After(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	if counted && openBelow(t, dir.History()) == 0 {
		t.Fatal("the archive was never opened")
	}
	k.Stop()
	if !counted {
		return
	}
	if n := openBelow(t, dir.History()); n != 0 {
		t.Fatalf("%d files of the archive open after the node stopped", n)
	}
}

func TestBuiltinCompactionProviderAndContextWindow(t *testing.T) {
	dir := home.Dir(t.TempDir())
	if err := config.Save(string(dir), config.Config{Name: "node", Access: "a1", Model: "gpt-big", APIKey: "sk-config-secret"}); err != nil {
		t.Fatal(err)
	}
	acc, err := dir.Credentials().Put(credentials.Access{Provider: "catprov", Credentials: llm.Credentials{Title: "Cat", Secret: []byte(`{"token":"tok-secret"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	listed := fmt.Sprintf(`{"at": %q, "providers": {"catprov": {"gpt-big": {}}}, "contexts": {"catprov": {"gpt-big": 200000}}}`, time.Now().Format(time.RFC3339))
	if err := os.WriteFile(dir.Catalog(), []byte(listed), 0o600); err != nil {
		t.Fatal(err)
	}
	catPlugin := plugin.New("catprov", func(ctx *plugin.Context, _ struct{}) error {
		plugin.Add(ctx, plugin.Provider{
			Name:    "catprov",
			Catalog: func(plugin.Access) string { return "catprov" },
		})
		return nil
	})
	k := kernel.New()
	if err := k.Start(catPlugin, assistantplugin.Plugin(dir)); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	builder, ok := kernel.Service[assistant.Builder](k)
	if !ok {
		t.Fatal("no builder")
	}
	providers := builder.ContextProviders()
	var comp *agent.ContextProvider
	for i := range providers {
		if providers[i].Name == agent.CompactionProvider {
			comp = &providers[i]
		}
	}
	if comp == nil {
		t.Fatalf("built-in compaction provider missing: %+v", providers)
	}
	if got := builder.ContextWindow(acc.ID, "gpt-big"); got != 200000 {
		t.Fatalf("ContextWindow = %d, want 200000", got)
	}
	if got := builder.ContextWindow("missing", "gpt-big"); got != 0 {
		t.Fatalf("ContextWindow(missing) = %d, want 0", got)
	}
	// Trigger Secrets callback via compaction prepare over a small budget.
	var sawPrompt string
	small := agent.BudgetsForContext(32_000)
	var msgs []openai.Message
	msgs = append(msgs, openai.Message{Role: "system", Content: "sys"})
	for i := range 26 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, openai.Message{Role: role, Content: fmt.Sprintf("m%d sk-config-secret tok-secret %s", i, strings.Repeat("a", 200))})
	}
	_, err = comp.Prepare(context.Background(), agent.Preparation{
		Processing: agent.Processing{
			Model: llmStub(func(_ context.Context, _ string, in []openai.Message, _ []openai.Tool) (openai.Message, error) {
				sawPrompt = in[1].Content
				return openai.Message{Content: "## Goal\nCompacted"}, nil
			}),
			ModelName:    "m",
			Conversation: agent.Conversation{ID: "c1"},
			Budgets:      small,
		},
		Messages: msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sawPrompt, "sk-config-secret") || strings.Contains(sawPrompt, "tok-secret") {
		t.Fatalf("secrets leaked into compaction prompt: %s", sawPrompt)
	}
}

type llmStub func(context.Context, string, []openai.Message, []openai.Tool) (openai.Message, error)

func (f llmStub) Complete(ctx context.Context, model string, msgs []openai.Message, tools []openai.Tool) (openai.Message, error) {
	return f(ctx, model, msgs, tools)
}

// Only the first profile of a node, the one in its root, runs the archivist:
// it alone gets the memories of every profile, and starts and stops the
// archivist as the node serves.

// openBelow counts the files below dir this process has open.
func openBelow(t *testing.T, dir string) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && strings.HasPrefix(target, dir+string(filepath.Separator)) {
			n++
		}
	}
	return n
}
