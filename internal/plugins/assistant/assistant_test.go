package assistant_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"ouroboros/internal/agent"
	"ouroboros/internal/assistant"
	"ouroboros/internal/cli"
	"ouroboros/internal/cli/clitest"
	"ouroboros/internal/config"
	"ouroboros/internal/history"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/internal/openai"
	assistantplugin "ouroboros/internal/plugins/assistant"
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
