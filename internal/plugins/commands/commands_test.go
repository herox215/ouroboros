package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/agent"
	"ouroboros/internal/assistant"
	"ouroboros/internal/credentials"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	"ouroboros/internal/llm"
	"ouroboros/internal/session"
	"ouroboros/plugin"
)

// node is a configured node with one access that offers old and new.
func node(t *testing.T) (home.Dir, *plugin.Owner, credentials.Access) {
	t.Helper()
	dir := home.Dir(t.TempDir())
	a, err := dir.Credentials().Put(credentials.Access{Provider: "quota", Name: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := `{"name":"alpha","access":"` + a.ID + `","model":"old"}`
	if err := os.WriteFile(filepath.Join(string(dir), "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, plugin.OwnerOf(dir), a
}

// quota lists the models and tells a balance, so that usage has something to
// report.
func quota() plugin.Provider {
	return plugin.Provider{
		Name: "quota",
		Models: func(context.Context, llm.Access) (llm.Models, error) {
			return llm.Models{Chat: []string{"old", "new"}}, nil
		},
		Usage: func(context.Context, llm.Access) (llm.Usage, error) {
			return llm.Usage{Balances: []llm.UsageBalance{{Currency: "USD", Amount: "1.00"}}}, nil
		},
	}
}

// answer is a conversation with an owner who says answer, and counts the
// questions asked.
func answer(ctx context.Context, text string, asked *int) context.Context {
	return agent.WithOwner(ctx, func(_ context.Context, _ json.RawMessage) (string, error) {
		*asked++
		return text, nil
	})
}

// change_model changes the model without asking itself: the permission rule
// of the tool does that, see config.DefaultAsk.
func TestChangeModel(t *testing.T) {
	dir, owner, a := node(t)
	tl := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil)
	cfg, err := tl.Configure(json.RawMessage(`{}`))
	if err != nil || !strings.Contains(cfg.Schema, "change_model") || !strings.Contains(cfg.Schema, "usage") {
		t.Fatalf("defaults: %+v, %v", cfg, err)
	}
	var asked int
	out, err := cfg.Run(answer(context.Background(), "", &asked), json.RawMessage(`{"command":"change_model","model":"new"}`))
	if err != nil || !strings.Contains(out, `"new"`) || asked != 0 {
		t.Fatalf("out %q, asked %d, %v", out, asked, err)
	}
	got, err := dir.Config()
	if err != nil || got.Model != "new" || got.Access != a.ID {
		t.Fatalf("config %+v, %v", got, err)
	}
}

// A model the access does not offer is refused before the owner is asked,
// and nothing is changed.
func TestChangeModelUnknown(t *testing.T) {
	dir, owner, _ := node(t)
	tl := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil)
	cfg, _ := tl.Configure(json.RawMessage(`{}`))
	var asked int
	_, err := cfg.Run(answer(context.Background(), "", &asked),
		json.RawMessage(`{"command":"change_model","model":"nope"}`))
	if err == nil || !strings.Contains(err.Error(), "does not offer") || !strings.Contains(err.Error(), "old, new") || asked != 0 {
		t.Fatalf("err %v, asked %d", err, asked)
	}
	if got, _ := dir.Config(); got.Model != "old" {
		t.Fatalf("model %q", got.Model)
	}
}

// Only the commands the settings name are offered, and one it does not know
// keeps the node from starting.
func TestSettings(t *testing.T) {
	_, owner, _ := node(t)
	tl := tool(owner, func() []plugin.Provider { return nil }, nil)
	cfg, err := tl.Configure(json.RawMessage(`{"commands":["usage"]}`))
	if err != nil || !strings.Contains(cfg.Schema, `"enum":["usage"]`) || !cfg.OwnerOnly || !cfg.ThreadOnly {
		t.Fatalf("restricted: %+v, %v", cfg, err)
	}
	if _, err := cfg.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new"}`)); err == nil || !strings.Contains(err.Error(), "no such command") {
		t.Fatalf("refused: %v", err)
	}
	if _, err := tl.Configure(json.RawMessage(`{"commands":["nope"]}`)); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("unknown: %v", err)
	}
}

// usage is what /usage shows: only the access the sessions and the thread
// are answered through now, with both models when they differ.
func TestUsage(t *testing.T) {
	_, owner, _ := node(t)
	tl := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil)
	cfg, err := tl.Configure(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := cfg.Run(context.Background(), json.RawMessage(`{"command":"usage"}`))
	if err != nil || !strings.Contains(out, "Work · sessions: old · thread: old") || !strings.Contains(out, "balance: 1.00 USD") {
		t.Fatalf("out %q, %v", out, err)
	}
}

// held is what usage reads of the sessions: the conversations to name, and
// what one of them holds of its context.
type held struct {
	info  []session.Info
	usage map[string]session.ContextUsage
}

func (h held) List(context.Context) ([]session.Info, error) { return h.info, nil }

func (h held) ContextOf(_ context.Context, id string) (session.ContextUsage, error) {
	u, ok := h.usage[id]
	if !ok {
		return session.ContextUsage{}, session.ErrNoSession
	}
	return u, nil
}

// TestUsageOfASession is usage with a session named: the context of that
// one, by its ID, the start of it or its title.
func TestUsageOfASession(t *testing.T) {
	_, owner, _ := node(t)
	h := held{
		info: []session.Info{
			{ID: "abc123", Title: "Merge the fixes"},
			{ID: "abc456", Title: "Another one"},
		},
		usage: map[string]session.ContextUsage{
			"abc123": {ID: "abc123", Title: "Merge the fixes", Model: "old", Bytes: 6 * 1024,
				Cache: assistant.Cache{Tokens: 12345, Cached: 10000}},
		},
	}
	cfg, err := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, h).Configure(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `session abc123 "Merge the fixes" · old · 12.3k tokens sent with the last call, 10.0k cached (81%) · context 6.0 KiB`
	for _, query := range []string{"abc123", "abc1", "merge the fixes"} {
		in, _ := json.Marshal(map[string]string{"command": "usage", "session": query})
		out, err := cfg.Run(context.Background(), in)
		if err != nil || !strings.Contains(out, "balance: 1.00 USD") || !strings.Contains(out, want) {
			t.Fatalf("%q: out %q, %v", query, out, err)
		}
	}
	out, err := contextText(context.Background(), h, "abc123", "")
	if err != nil || !strings.Contains(out, `this conversation "Merge the fixes" · old · 12.3k tokens`) {
		t.Fatalf("current: out %q, %v", out, err)
	}
	if _, err := cfg.Run(context.Background(), json.RawMessage(`{"command":"usage","session":"abc"}`)); err == nil || !strings.Contains(err.Error(), "names 2 sessions") {
		t.Fatalf("ambiguous: %v", err)
	}
	if _, err := cfg.Run(context.Background(), json.RawMessage(`{"command":"usage","session":"nope"}`)); err == nil || !strings.Contains(err.Error(), "no session matches") {
		t.Fatalf("unknown: %v", err)
	}
}

// efforted records the efforts set in sessions.
type efforted struct{ id, effort string }

func (e *efforted) SetEffort(_ context.Context, id, effort string) error {
	e.id, e.effort = id, effort
	return nil
}

func (e *efforted) List(context.Context) ([]session.Info, error) { return nil, nil }

func (e *efforted) ContextOf(context.Context, string) (session.ContextUsage, error) {
	return session.ContextUsage{}, session.ErrNoSession
}

// change_effort sets the effort of the node, and "auto" leaves it to the
// model; it needs no question to the owner.
func TestChangeEffort(t *testing.T) {
	dir, owner, _ := node(t)
	cfg, err := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil).Configure(json.RawMessage(`{}`))
	if err != nil || !strings.Contains(cfg.Schema, "change_effort") || !strings.Contains(cfg.Schema, `"effort"`) {
		t.Fatalf("defaults: %+v, %v", cfg, err)
	}
	var asked int
	out, err := cfg.Run(answer(context.Background(), "", &asked), json.RawMessage(`{"command":"change_effort","effort":"high"}`))
	if err != nil || !strings.Contains(out, "high") || !strings.Contains(out, "next message") || asked != 0 {
		t.Fatalf("out %q, asked %d, %v", out, asked, err)
	}
	if !strings.Contains(out, "an effort of its own keeps it") {
		t.Fatalf("a conversation with an effort of its own is not said to keep it: %q", out)
	}
	if got, err := dir.Config(); err != nil || got.Effort != "high" {
		t.Fatalf("config %+v, %v", got, err)
	}
	if out, err = cfg.Run(context.Background(), json.RawMessage(`{"command":"change_effort","effort":"auto"}`)); err != nil || !strings.Contains(out, "auto") {
		t.Fatalf("auto: %q, %v", out, err)
	}
	if got, _ := dir.Config(); got.Effort != "" {
		t.Fatalf("effort %q", got.Effort)
	}
}

// An unknown effort, a missing one and an unknown scope fail, naming what
// there is, and change nothing.
func TestChangeEffortInvalid(t *testing.T) {
	dir, owner, _ := node(t)
	cfg, _ := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil).Configure(json.RawMessage(`{}`))
	for in, want := range map[string]string{
		`{"command":"change_effort","effort":"huge"}`:                      "auto, none, low, medium, high, max",
		`{"command":"change_effort"}`:                                      "needs an effort",
		`{"command":"change_effort","effort":"low","scope":"nowhere"}`:     "node or session",
		`{"command":"change_effort","effort":" HIGH ","scope":" Nowhere"}`: "node or session",
	} {
		if _, err := cfg.Run(context.Background(), json.RawMessage(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", in, err)
		}
	}
	if got, _ := dir.Config(); got.Effort != "" {
		t.Fatalf("effort %q", got.Effort)
	}
}

// With the scope session the effort of the conversation the command runs in
// changes, and the node's stays.
func TestChangeEffortSession(t *testing.T) {
	dir, owner, _ := node(t)
	s := &efforted{}
	providers := func() []plugin.Provider { return []plugin.Provider{quota()} }
	cfg, _ := tool(owner, providers, s).Configure(json.RawMessage(`{}`))
	out, err := changeEffort(context.Background(), owner, providers, s, "thread-1", args{Effort: "low", Scope: "session"})
	if err != nil || !strings.Contains(out, "this conversation") || s.id != "thread-1" || s.effort != "low" {
		t.Fatalf("out %q, %+v, %v", out, s, err)
	}
	if got, _ := dir.Config(); got.Effort != "" {
		t.Fatalf("node effort %q", got.Effort)
	}
	if _, err := cfg.Run(context.Background(), json.RawMessage(`{"command":"change_effort","effort":"low","scope":"session"}`)); err == nil {
		t.Fatal("no conversation: want an error")
	}
}

// The setting can leave change_effort out.
func TestChangeEffortSetting(t *testing.T) {
	_, owner, _ := node(t)
	cfg, err := tool(owner, func() []plugin.Provider { return nil }, nil).Configure(json.RawMessage(`{"commands":["usage"]}`))
	if err != nil || !strings.Contains(cfg.Schema, `"enum":["usage"]`) {
		t.Fatalf("%+v, %v", cfg, err)
	}
	if _, err := cfg.Run(context.Background(), json.RawMessage(`{"command":"change_effort","effort":"low"}`)); err == nil || !strings.Contains(err.Error(), "no such command") {
		t.Fatalf("refused: %v", err)
	}
}

// Where models.dev lists the model, only the efforts it takes are accepted,
// and a refused one names them.
func TestChangeEffortListed(t *testing.T) {
	dir, owner, _ := node(t)
	q := quota()
	q.Catalog = func(llm.Access) string { return "quota" }
	listed := fmt.Sprintf(`{"at": %q, "providers": {"quota": {"old": {"efforts": ["low", "max"]}}}}`, time.Now().Format(time.RFC3339))
	if err := os.WriteFile(dir.Catalog(), []byte(listed), 0o600); err != nil {
		t.Fatal(err)
	}
	providers := func() []plugin.Provider { return []plugin.Provider{q} }
	_, err := changeEffort(context.Background(), owner, providers, nil, "", args{Effort: "high"})
	if err == nil || !strings.Contains(err.Error(), "does not take") || !strings.Contains(err.Error(), "auto, low, max") {
		t.Fatalf("err %v", err)
	}
	if _, err := changeEffort(context.Background(), owner, providers, nil, "", args{Effort: "max"}); err != nil {
		t.Fatal(err)
	}
}

// failing is a session service that refuses every effort.
type failing struct{ efforted }

func (failing) SetEffort(context.Context, string, string) error { return session.ErrNoEffort }

// What cannot be set is reported: the node without a configuration, and a
// session that refuses.
func TestChangeEffortFails(t *testing.T) {
	providers := func() []plugin.Provider { return nil }
	bare := plugin.OwnerOf(home.Dir(t.TempDir()))
	if _, err := changeEffort(context.Background(), bare, providers, nil, "", args{Effort: "low"}); err == nil {
		t.Fatal("unconfigured node: want an error")
	}
	_, owner, _ := node(t)
	if _, err := changeEffort(context.Background(), owner, providers, failing{}, "x", args{Effort: "low", Scope: "session"}); err == nil {
		t.Fatal("session: want an error")
	}
}

// brokenList fails whenever the sessions are listed.
type brokenList struct{ held }

func (brokenList) List(context.Context) ([]session.Info, error) {
	return nil, fmt.Errorf("disk offline")
}

// TestPluginWiring starts the plugin in a kernel with a provider and a session
// service and runs the contributed tool through its registered providers.
func TestPluginWiring(t *testing.T) {
	_, owner, _ := node(t)
	k := kernel.New()
	provideSessions := plugin.NewService("sessions", func(*plugin.Context, struct{}) (struct{ Sessions *session.Service }, error) {
		return struct{ Sessions *session.Service }{Sessions: session.New(nil)}, nil
	})
	provideQuota := plugin.New("quota", func(ctx *plugin.Context, _ struct{}) error {
		plugin.Add(ctx, quota())
		return nil
	})
	if err := k.Start(provideSessions, provideQuota, Plugin(owner)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Stop)
	tools := plugin.All[plugin.Tool](k.Context())
	if len(tools) != 1 || tools[0].Name != Tool {
		t.Fatalf("tools: %+v", tools)
	}
	out, err := tools[0].Run(context.Background(), json.RawMessage(`{"command":"usage"}`))
	if err != nil || !strings.Contains(out, "balance: 1.00 USD") {
		t.Fatalf("out %q, %v", out, err)
	}
}

// TestConfigureAndDecodeErrors covers invalid tool configuration, empty allowed
// commands, malformed call arguments, and a command absent from the registry.
func TestConfigureAndDecodeErrors(t *testing.T) {
	_, owner, _ := node(t)
	tl := tool(owner, func() []plugin.Provider { return nil }, nil)
	if _, err := tl.Configure(json.RawMessage(`{"unknown":true}`)); err == nil || !strings.Contains(err.Error(), "settings of the tool command") {
		t.Fatalf("unknown field: %v", err)
	}
	none, err := tl.Configure(json.RawMessage(`{"commands":[]}`))
	if err != nil || !strings.Contains(none.Description, "No command is configured") {
		t.Fatalf("empty commands: %+v, %v", none, err)
	}
	if _, err := none.Run(context.Background(), json.RawMessage(`{"command":"usage"}`)); err == nil || !strings.Contains(err.Error(), "this tool runs none") {
		t.Fatalf("run with none allowed: %v", err)
	}
	if _, err := none.Run(context.Background(), json.RawMessage(`{`)); err == nil {
		t.Fatal("malformed arguments: want an error")
	}
	if _, err := runFor(nil, []string{"ghost"})(context.Background(), json.RawMessage(`{"command":"ghost"}`)); err == nil || !strings.Contains(err.Error(), "no such command") {
		t.Fatalf("unregistered command: %v", err)
	}
}

// TestUsageAndSessionMatchingBranches covers context formatting variants,
// missing conversations, session listing errors, substring matching, and
// truncation of long ambiguous session lists.
func TestUsageAndSessionMatchingBranches(t *testing.T) {
	h := held{
		info: []session.Info{
			{ID: "s1", Title: "Alpha target"},
			{ID: "s2"},
			{ID: "s3", Title: "Three"},
			{ID: "s4", Title: "Four"},
			{ID: "s5", Title: "Five"},
			{ID: "s6", Title: "Six"},
			{ID: "s7", Title: "Missing context"},
			{ID: "s8", Title: "Small cache"},
			{ID: "s9", Title: "Bytes only"},
			{ID: "s10", Title: "Fresh"},
		},
		usage: map[string]session.ContextUsage{
			"s1":  {ID: "s1", Title: "Alpha target", Bytes: 2048, Running: true, Cache: assistant.Cache{Tokens: 500, Cached: 250}},
			"s8":  {ID: "s8", Cache: assistant.Cache{Tokens: 400, Cached: 100}},
			"s9":  {ID: "s9", Bytes: 1024, Running: true},
			"s10": {ID: "s10"},
		},
	}

	if out, err := contextText(context.Background(), h, "", ""); err != nil || out != "" {
		t.Fatalf("no id: %q, %v", out, err)
	}
	if out, err := contextText(context.Background(), h, "unknown-current", ""); err != nil || out != "" {
		t.Fatalf("unheld current conversation: %q, %v", out, err)
	}
	if _, err := contextText(context.Background(), h, "", "Missing context"); !strings.Contains(fmt.Sprint(err), "no such session") && err == nil {
		t.Fatalf("named session without context: %v", err)
	}
	if out, err := contextText(context.Background(), h, "", "target"); err != nil || !strings.Contains(out, "500 tokens sent with the last call, 250 cached (50%)") || !strings.Contains(out, "an answer is on its way") {
		t.Fatalf("substring match and sub-1k tokens: %q, %v", out, err)
	}
	if out, err := contextText(context.Background(), h, "s9", ""); err != nil || !strings.Contains(out, "no tokens reported of the last call") || !strings.Contains(out, "an answer is on its way") {
		t.Fatalf("bytes without tokens: %q, %v", out, err)
	}
	if out, err := contextText(context.Background(), h, "s10", ""); err != nil || !strings.Contains(out, "no call of the LLM yet") {
		t.Fatalf("fresh session: %q, %v", out, err)
	}
	if _, err := sessionNamed(context.Background(), brokenList{}, "s1"); err == nil || !strings.Contains(err.Error(), "cannot list the sessions") {
		t.Fatalf("broken list: %v", err)
	}
	if _, err := sessionNamed(context.Background(), h, "s"); err == nil || !strings.Contains(err.Error(), "s2,") || !strings.Contains(err.Error(), "and 5 more") {
		t.Fatalf("ambiguous over five: %v", err)
	}

	// Corrupt config makes usage fail when reading CurrentUsage.
	dir, owner, _ := node(t)
	if err := os.WriteFile(filepath.Join(string(dir), "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	tl := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil)
	if _, err := tl.Run(context.Background(), json.RawMessage(`{"command":"usage"}`)); err == nil {
		t.Fatal("corrupt config: want an error")
	}
}

// TestChangeModelScopesAndErrors covers all scopes and failure paths of
// change_model and checkModel.
func TestChangeModelScopesAndErrors(t *testing.T) {
	dir, owner, a := node(t)
	tl := tool(owner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil)

	for _, scope := range []string{"sessions", "thread"} {
		in, _ := json.Marshal(map[string]string{"command": "change_model", "model": "new", "scope": scope})
		out, err := tl.Run(context.Background(), in)
		if err != nil || !strings.Contains(out, `"new"`) {
			t.Fatalf("scope %s: %q, %v", scope, out, err)
		}
	}

	if _, err := tl.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":" "}`)); err == nil || !strings.Contains(err.Error(), "needs a model") {
		t.Fatalf("missing model: %v", err)
	}
	if _, err := tl.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new","scope":"bogus"}`)); err == nil || !strings.Contains(err.Error(), "no such scope") {
		t.Fatalf("bad scope: %v", err)
	}
	if _, err := tl.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new","access":"missing"}`)); err == nil || !strings.Contains(err.Error(), "no access missing") {
		t.Fatalf("missing access: %v", err)
	}

	// Provider listing no models (with and without a provider error).
	emptyTool := tool(owner, func() []plugin.Provider {
		return []plugin.Provider{{
			Name:   "quota",
			Models: func(context.Context, llm.Access) (llm.Models, error) { return llm.Models{}, nil },
		}}
	}, nil)
	if _, err := emptyTool.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new"}`)); err == nil || !strings.Contains(err.Error(), "lists no models") {
		t.Fatalf("empty models: %v", err)
	}
	errTool := tool(owner, func() []plugin.Provider {
		return []plugin.Provider{{
			Name: "quota",
			Models: func(context.Context, llm.Access) (llm.Models, error) {
				return llm.Models{}, fmt.Errorf("upstream down")
			},
		}}
	}, nil)
	if _, err := errTool.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new"}`)); err == nil || !strings.Contains(err.Error(), "upstream down") {
		t.Fatalf("provider error: %v", err)
	}

	// Unconfigured node: no default access for the scope, and checkModel fails
	// when an explicit access is passed.
	bareDir := home.Dir(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(bareDir), "config.json"), []byte(`{"name":"bare"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bareOwner := plugin.OwnerOf(bareDir)
	bareTool := tool(bareOwner, func() []plugin.Provider { return []plugin.Provider{quota()} }, nil)
	if _, err := bareTool.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new"}`)); err == nil || !strings.Contains(err.Error(), "no access is set up") {
		t.Fatalf("no access set up: %v", err)
	}
	if _, err := bareTool.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new","access":"`+a.ID+`"}`)); err == nil || !strings.Contains(err.Error(), "cannot list the models") {
		t.Fatalf("unconfigured models list: %v", err)
	}

	// Corrupt config when saving after checkModel succeeded, and on entry to CurrentLLMs.
	corruptOnSave := tool(owner, func() []plugin.Provider {
		return []plugin.Provider{{
			Name: "quota",
			Models: func(context.Context, llm.Access) (llm.Models, error) {
				_ = os.WriteFile(filepath.Join(string(dir), "config.json"), []byte("{"), 0o600)
				return llm.Models{Chat: []string{"new"}}, nil
			},
		}}
	}, nil)
	if _, err := corruptOnSave.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new"}`)); err == nil {
		t.Fatal("save failure: want an error")
	}
	if _, err := tl.Run(context.Background(), json.RawMessage(`{"command":"change_model","model":"new"}`)); err == nil {
		t.Fatal("corrupt CurrentLLMs: want an error")
	}
}

func TestContextTextUtilizationAndCompaction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage session.ContextUsage
		wants []string
	}{
		{
			name: "tokens_and_compacted",
			usage: session.ContextUsage{
				ID: "s1", Model: "gpt", Bytes: 40_000,
				Cache: assistant.Cache{
					Tokens: 50_000, Cached: 25_000, ContextWindow: 200_000,
					Compaction: agent.CompactionStatus{Active: true, Compactions: 2, SummaryBytes: 2048},
				},
			},
			wants: []string{"25% of 200.0k", "compacted 2x (summary 2.0 KiB)"},
		},
		{
			name: "bytes_fallback_and_active",
			usage: session.ContextUsage{
				ID: "s2", Model: "gpt", Bytes: 16_000,
				Cache: assistant.Cache{
					ContextWindow: 32_000,
					Compaction:    agent.CompactionStatus{Active: true},
				},
			},
			wants: []string{"12% of 32.0k", "compaction active"},
		},
		{
			name: "window_only_and_fallback_error",
			usage: session.ContextUsage{
				ID: "s3", Model: "gpt",
				Cache: assistant.Cache{
					ContextWindow: 128_000,
					Compaction:    agent.CompactionStatus{Active: true, Fallbacks: 1, LastError: "timeout"},
				},
			},
			wants: []string{"window 128.0k", "compaction fallback (1x, last error: timeout)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := held{usage: map[string]session.ContextUsage{tc.usage.ID: tc.usage}}
			got, err := contextText(context.Background(), src, tc.usage.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.wants {
				if !strings.Contains(got, w) {
					t.Errorf("got %q, want substring %q", got, w)
				}
			}
		})
	}
}
