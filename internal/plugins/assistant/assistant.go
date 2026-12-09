// Package assistant is the plugin that builds the agents of the node.
package assistant

import (
	"context"
	"encoding/json"

	"ouroboros/internal/agent"
	"ouroboros/internal/assistant"
	"ouroboros/internal/history"
	"ouroboros/internal/home"
	"ouroboros/internal/llm"
	"ouroboros/internal/memory"
	"ouroboros/internal/modelsdev"
	"ouroboros/internal/presentation"
	"ouroboros/plugin"
)

// services are what the plugin provides.
type services struct {
	Builder   assistant.Builder
	Assistant *assistant.Assistant
}

// Plugin provides the blueprint of the agents of the node in dir and the
// assistant of its owner. The agents answer with the model of the access the
// configuration names, through the plugin.Provider that signed in to it. They get every plugin.Tool a plugin
// contributed, as far as the owner allows it in the configuration, and the
// agent of the owner the tools to see that configuration and to propose
// changes of it, which wait in dir for the owner to decide. What the assistant
// does on the way to an answer is written to the log in dir.
//
// Every answer of the agents is archived in dir, see Archived: the sessions
// of the owner are kept there, and the history plugin searches it.
func Plugin(dir home.Dir) plugin.Plugin {
	return plugin.NewService("assistant", func(ctx *plugin.Context, _ struct{}) (services, error) {
		var bot *assistant.Assistant
		archive := history.Open(dir.History())
		ctx.OnStop(func() { archive.Close() })
		memories := memory.NewLazy(dir.History())
		ctx.OnStop(memories.Close)
		archived := Archived(archive, func(id string) history.Statistics {
			cache, _ := json.Marshal(bot.Cache(id))
			return history.Statistics{Context: bot.Context(id), Cache: cache}
		})
		// The accesses of the node, with the providers the plugins contributed.
		book := llm.Book{Store: dir.Credentials(), Providers: func() []llm.Provider { return plugin.All[plugin.Provider](ctx) }}
		models := modelsdev.Open(dir.Catalog(), dir.Log)
		compactor := agent.NewCompactor(agent.CompactorOptions{
			Secrets: func() []string {
				var out []string
				if cfg, err := dir.Config(); err == nil {
					out = append(out, assistant.ConfigSecrets(cfg)...)
				}
				return append(out, book.Secrets()...)
			},
		})
		plugin.Add(ctx, compactor.Provider())
		builder := assistant.Builder{
			LLM:              book.Model,
			Accesses:         book,
			ContextProviders: func() []agent.ContextProvider { return plugin.All[plugin.ContextProvider](ctx) },
			AnswerHooks: func() []agent.AnswerHook {
				return append([]agent.AnswerHook{archived}, plugin.All[plugin.AnswerHook](ctx)...)
			},
			Tools: func() []agent.Tool { return plugin.All[plugin.Tool](ctx) },
			ContextWindow: func(access, model string) int {
				provider := book.Catalog(access)
				if provider == "" {
					return 0
				}
				n, _ := models.ContextWindow(provider, model)
				return n
			},
			CompactionStatus: compactor.Status,
			ForgetCompaction: compactor.Forget,
			Workspace:        dir.WorkingDir(),
		}.WithConfig(dir.Config, dir.Proposals()).WithMemories(memories.Store).WithAgents(dir.Agents()).WithAllowing(dir.Allow)
		bot = assistant.New(dir.Config, builder, dir.Log).WithDebug(dir.Debug).WithYolo(dir.Yolo)
		plugin.Add(ctx, plugin.ToolView{Tool: assistant.ToolDelegate, Show: assistant.Delegating, Detail: assistant.HowItEnded})
		return services{builder, bot}, nil
	})
}

// Archived is the hook that keeps every answer that ended in archive. It comes
// before the hooks of the plugins. A failure is its diagnostic, and leaves the
// answer as it is.
func Archived(archive *history.Archive, statistics ...func(string) history.Statistics) agent.AnswerHook {
	return agent.AnswerHook{Name: assistant.ArchiveHook, After: func(ctx context.Context, o agent.AnswerOutcome) error {
		who := history.Who{Session: o.Conversation.ID}
		terminalID := presentation.Terminal(ctx)
		if len(statistics) > 0 {
			stats := statistics[0](who.Session)
			stats.PresentationID = terminalID
			return archive.Append(who, o.Messages, o.Err, stats)
		}
		return archive.AppendWithPresentationID(who, o.Messages, o.Err, terminalID)
	}}
}
