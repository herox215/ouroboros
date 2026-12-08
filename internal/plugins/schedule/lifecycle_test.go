package schedule

import (
	"context"
	"os"
	"testing"
	"time"

	"ouroboros/internal/agents"
	"ouroboros/internal/assistant"
	"ouroboros/internal/home"
	"ouroboros/internal/kernel"
	store "ouroboros/internal/schedule"
	"ouroboros/internal/session"
	"ouroboros/plugin"
)

type pluginSessions struct {
	plugin.Sessions
	fake *fakeSessions
}

func (p pluginSessions) RunScheduled(ctx context.Context, name, text, directory, as string, ask bool, tools ...string) (string, <-chan plugin.ScheduledResult, error) {
	return p.fake.RunScheduled(ctx, name, text, directory, as, ask, tools...)
}

func TestPluginCompositionAndKernelStop(t *testing.T) {
	dir := home.Dir(t.TempDir())
	st, err := store.Open(dir.Schedule())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, err = st.Create(store.Job{Name: "Test", Text: "Fixture", At: now.Add(-time.Minute).Format(time.RFC3339), Zone: "UTC"}, now.Add(-2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSessions{calls: make(chan invocation, 5)}
	provider := plugin.NewService("fixture", func(*plugin.Context, struct{}) (struct {
		Sessions plugin.Sessions
		Builder  assistant.Builder
	}, error) {
		return struct {
			Sessions plugin.Sessions
			Builder  assistant.Builder
		}{Sessions: pluginSessions{fake: f}}, nil
	})
	k := kernel.New()
	if err := k.Start(Plugin(dir), provider); err != nil {
		t.Fatal(err)
	}
	defer k.Stop()
	tools := plugin.All[plugin.Tool](k.Context())
	serving := plugin.All[plugin.Serving](k.Context())
	if len(tools) != 2 || len(serving) != 1 {
		t.Fatalf("bad contributions: %d tools, %d serving", len(tools), len(serving))
	}
	select {
	case <-f.calls:
		t.Fatal("composition dispatched before Serving.Start")
	default:
	}
	serving[0].Start()
	c := receive(t, f)
	// Kernel shutdown must also stop a scheduler when Serving.Stop was omitted.
	k.Stop()
	if c.ctx.Err() == nil {
		t.Fatal("kernel stop left scheduled answer running")
	}
	serving[0].Start()
	serving[0].Stop()
	select {
	case <-f.calls:
		t.Fatal("retired plugin restarted")
	default:
	}
}

func TestPluginArchivistMemoriesAndConversationsHooks(t *testing.T) {
	for _, brokenHistory := range []bool{false, true} {
		dir := home.Dir(t.TempDir())
		if brokenHistory {
			if err := os.WriteFile(dir.History(), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(dir.Schedule()+".defaults", []byte(seededTools), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(dir.Schedule())
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		job, err := st.Create(store.Job{
			Name:     archivistName,
			Text:     "Tidy",
			At:       now.Add(-time.Minute).Format(time.RFC3339),
			Zone:     "UTC",
			Ask:      "never",
			Agent:    agents.Archivist,
			Memories: "stale",
		}, now.Add(-2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Update(job.ID, func(j *store.Job) error { j.Memories = "stale"; return nil }, now.Add(-2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		f := &fakeSessions{calls: make(chan invocation, 5)}
		provider := plugin.NewService("fixture", func(*plugin.Context, struct{}) (struct {
			Sessions plugin.Sessions
			Builder  assistant.Builder
		}, error) {
			return struct {
				Sessions plugin.Sessions
				Builder  assistant.Builder
			}{Sessions: pluginSessions{fake: f}}, nil
		})
		k := kernel.New()
		if err := k.Start(Plugin(dir), provider); err != nil {
			t.Fatal(err)
		}
		serving := plugin.All[plugin.Serving](k.Context())
		serving[0].Start()
		c := receive(t, f)
		c.result <- session.ScheduledResult{Text: "tidied"}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if reopened, err := store.Open(dir.Schedule()); err == nil {
				if got, err := reopened.Get(job.ID); err == nil && len(got.Runs) == 1 {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		serving[0].Stop()
		k.Stop()
	}
}
