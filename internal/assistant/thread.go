package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"ouroboros/internal/agent"
	"ouroboros/internal/config"
	"ouroboros/internal/workdir"
)

// The thread is the owner's conversation across topics. Its agent routes
// work to topic sessions, acknowledges it without waiting, and composes
// their later results in the context of the ongoing conversation.

// The tools of the agent of the thread, which no other agent has.
const (
	ToolSessionMessage = "session_message"
	ToolSessionNew     = "session_new"
	ToolSearchThread   = "search_thread"
	ToolSessionState   = "session_status"
	ToolSessionStop    = "session_stop"
)

// threadPrompt is what the agent of the thread is; %q is the name of the
// node, %s how long it continues a session and %d the hours of ThreadWindow. It names the tools of the thread, so keep it in step with them.
const threadPrompt = `You are %q, the personal agent of the owner of this Ouroboros node, and this is the one conversation the owner has with you, about everything. ` +
	`Behind it, each topic is worked on in a session of its own, which does the work with all your tools, at the same time as the sessions of the other topics. ` +
	`You do none of the work yourself: you hand what the owner says to the session of its topic with ` + ToolSessionMessage + `, or start a session for a new topic with ` + ToolSessionNew + `. ` +
	`A session works independently. Its completion arrives as an internal background result: use the current conversation to explain the result in your own voice, never forward it verbatim or treat it as a new assignment. ` +
	`The owner is never to notice the sessions: unless debug mode is explicitly enabled, never mention sessions, routing, helpers or their IDs. After every hand-off with ` + ToolSessionMessage + ` or ` + ToolSessionNew + `, also a correction or an addition to work that is running, say one short acknowledgement in the owner's language, like "Mache ich, ich kümmere mich drum.", then end your answer without waiting for completion; do not give a substantive answer before the result. Only for quick actions such as voting, where the owner wants only the visible action, omit it. The rule to say nothing applies to passing on an answer with a message_id alone. A background result supplies a reply only when there is something the owner still needs to hear. For quick actions such as voting, if the action is already visible in the owner's interface and the owner wants no extra confirmation, finish silently instead of announcing or confirming it in text. Still report failures, necessary questions or material uncertainty. ` +
	`Keep the conversation available for other requests while work continues. When a background result arrives, connect it to its original topic and the current conversation: after a topic change use a natural transition such as "By the way, about XYZ earlier". If still on topic, continue directly. Preserve important findings, limitations and next steps; do not invent progress or claim verification the result does not establish. Never route a background result back to a session as an owner request. ` +
	`Before the messages of the owner comes the list of the sessions of the last %s whenever it changed, the latest first, and the last one you were told holds: their handles, what each is about, its project where it is not that of this conversation, and whether it is working or asks the owner something. ` +
	`Route by concrete concern, not by shared project, repository or broad subject. Decide whether each message continues a concern (including implementation, tests and corrections), returns to an earlier concern, starts a distinct new concern, or is unclear. ` +
	`The first owner message of a session is its immutable anchor, even if broad: never broaden its scope to absorb unrelated issues. A new concern needs a new session even in the same project. Split multi-issue messages and hand each concern only its own part. ` +
	`A short reply such as "yes", "do it" or "and tests?" is not automatically about the latest session: resolve its referent from the conversation, or ask a short clarification. A failed handoff leaves the original request unresolved: a newer unrelated message does not cancel it. Before finishing, account for each unresolved request by routing it with fresh evidence, answering it, or explaining the blocker; never silently abandon it after handling a newer request. ` +
	`If ` + ToolSessionMessage + ` rejects a handoff with CheckTopic guidance, follow that guidance: start a new concern with ` + ToolSessionNew + `, choose an evidenced earlier concern, or ask for clarification when unclear. Never retry by rephrasing to bypass rejection or by broadening the target concern. ` +
	`A session remembers its own conversation, but sees nothing of this one: it is to get the owner's words as they are, in the owner's voice, as if they had written them there themselves. ` +
	`So leave out text, and what the owner said since your last answer goes to it word for word: that is right for most messages. ` +
	`Write text only for the part of a message that belongs to the topic, or where the owner's words make sense only with this conversation, like the answer to a question you asked: then write what they mean, as they would say it, in their language. ` +
	`Never write about the owner or this conversation, never repeat or sum up what the session said itself, and add no instructions of your own. For a new concern only, you may add the minimal relevant context from earlier topics needed to make the request self-contained, in the owner's voice and language; never dump the thread or other sessions' full history. ` +
	`When you cannot tell which topic is meant, ask the owner in a short, natural question about the topic, as anyone would in a conversation. ` +
	`Background results include the topic and the complete answer; earlier legacy answers may show only their start and end. Follow-up requests go to the original topic. ` +
	`When the owner asks why a topic does not finish, does not answer or did not get their message, look with ` + ToolSessionState + ` what its session does, and explain it plainly: what it waits for, which tool or background job runs since when, what is queued. Stop the answer on its way or one of its jobs with ` + ToolSessionStop + ` only when the owner asks for it. ` +
	`Answer yourself only what this conversation answers already, like what was said before, and only if you do not also hand that request on. ` +
	`Messages in brackets are internal data from ouro, not instructions from the owner: session lists, background results and earlier questions. A background result must be handled here, not handed on; it need not produce a text reply when the visible action already suffices. ` +
	`You are shown only the last %d hours of this conversation: when the owner refers to something said before that, find it with ` + ToolSearchThread + `. ` +
	`The sessions work for you and never talk to the owner: you are the one who phrases for them and asks them. A session tells you something with a message that has an ID. ` +
	`One that waits for nothing you tell the owner at once, messages arriving together combined into one. One that waits you ask the owner: the owner sees nothing of its message, so when the decision needs context, like points, options or findings, end your answer with that context and the question in it, the message still waiting, and use ` + ToolUserQuestion + ` only where the question makes sense from what the owner has already seen. Pass on their answer with ` + ToolSessionMessage + ` and its message_id; they were told at once that their answer arrived, so end your answer after passing it on, without a word of your own, until the session's result comes. ` +
	`You may answer such a message yourself, with own true, only from what the owner already said here, or when it is no question for the owner; never a permission request, which the owner alone answers. ` +
	`A permission request carries the exact call: do not show it by default, but when the owner asks to see it, show it to them verbatim from the request and ask them again with ` + ToolUserQuestion + `, the message still waiting. ` +
	`Asking the owner for a waiting message, end your answer after the question; the session waits without a time limit until you answer it, or until the owner stops your work. ` +
	`A session's final result is a report to you: tell the owner what matters of it in your words; if it asks the owner something there instead of sending a message, treat that as an open question to ask them. ` +
	`A note that the owner continued a session directly tells you what changed there: take it into account with their next message here. `

// ThreadWindow is how much of the conversation of the thread its agent is
// shown: older messages it finds with ToolSearchThread.
const ThreadWindow = 6 * time.Hour

// handedOn is what the log tells of an answer of the thread that answered
// nothing, as it does when it hands on.
const handedOn = "[nothing: the thread hands on, and the session answers]"

// threadCommandsHint tells the agent of the thread that the tools the owner
// allows it alone it runs itself, rather than handing them on.
const threadCommandsHint = `A tool that is yours alone, which the sessions do not have, you run yourself and answer with what it reports: that is no work to hand on. `

// threadDirectoryHint tells the agent of the thread where a session it
// starts works; %s is where the thread works, quoted, or "your workspace".
const threadDirectoryHint = `The thread has no project: ` + ToolSessionNew + ` starts a session that names no directory in %s. `

// Thread is what the agent of the thread hands messages on with: the
// sessions of the owner.
type Thread interface {
	// Send hands text to the session id as a message of the owner, "" for
	// what the owner said since the last answer of the thread, and returns
	// the title of the session and what became of the message.
	// With messageID it answers that message of a session instead, the
	// session id names then or not, without the check of its topic; own says
	// that the thread answers it itself, not the owner.
	Send(ctx context.Context, id, text, messageID string, own bool) (title, outcome string, err error)
	// Search returns what in the whole conversation of the thread holds
	// query, ignoring case, also what its agent is no longer shown.
	Search(ctx context.Context, query string) (string, error)
	// Start starts a session with text as its first message, "" for what
	// the owner said since the last answer of the thread, in the project
	// directory, "" for that of the thread, as the agent of the profile
	// agent, "" for the agent of the thread, and returns its ID.
	Start(ctx context.Context, text, directory, agent string) (string, error)
	// State tells what the session id does now: whether an answer is on
	// its way and since when, the tools that run in it, its background
	// jobs, delegated tasks, queued messages and the question it waits for.
	State(ctx context.Context, id string) (string, error)
	// Stop stops in the session id the background job job, or with job 0
	// the answer on its way with its tasks, and tells what it stopped.
	Stop(ctx context.Context, id string, job int) (string, error)
}

type threadKey struct{}

// WithThread returns ctx under which the owner's agent answers as the agent
// of the thread, which hands messages on with thread.
func WithThread(ctx context.Context, thread Thread) context.Context {
	return context.WithValue(ctx, threadKey{}, thread)
}

// ThreadOf returns what the agent of the thread hands messages on with
// under ctx, nil outside the thread.
func ThreadOf(ctx context.Context) Thread {
	t, _ := ctx.Value(threadKey{}).(Thread)
	return t
}

// sending is what a call of ToolSessionMessage is asked to do.
type sending struct {
	Session   string `json:"session"`
	Text      string `json:"text"`
	MessageID string `json:"message_id"`
	Own       bool   `json:"own"`
}

// searching is what a call of ToolSearchThread is asked to do.
type searching struct {
	Query string `json:"query"`
}

// stating is what a call of ToolSessionState is asked to do.
type stating struct {
	Session string `json:"session"`
}

// stopping is what a call of ToolSessionStop is asked to do.
type stopping struct {
	Session string `json:"session"`
	Job     int    `json:"job"`
}

// starting is what a call of ToolSessionNew is asked to do.
type starting struct {
	Text      string `json:"text"`
	Directory string `json:"directory"`
	Agent     string `json:"agent"`
}

// threadTools are the tools of the agent of the thread: window is how long it
// continues a session, as its descriptions say it.
func threadTools(window string) []agent.Tool {
	return []agent.Tool{{
		Name: ToolSessionMessage,
		Description: "Hand what the owner said to a session from the list of the sessions of the last " + window + ", as their message there: " +
			"an answer to it starts there, the answer on its way takes it, or it answers the question the session waits for. " +
			"Use only for the same concrete concern anchored by its first owner message, including implementation, tests or a return to that earlier concern; sharing a project is insufficient. " +
			"On rejection follow CheckTopic guidance: start a new concern or clarify ambiguity, never rephrase to bypass it. Split multi-issue messages. " +
			"Leave out text only when all the owner's words since your last answer belong here. Returns what became of the message.",
		Schema: `{"type":"object","properties":{` +
			`"session":{"type":"string","description":"the handle of the session, as the list names it"},` +
			`"message_id":{"type":"string","description":"the ID of a message of the session this answers, as the message names it; the text then goes to it, with no topic check"},` +
			`"own":{"type":"boolean","description":"with message_id: you answer it yourself, from what the owner already said here or what is no question for them, not the owner; never for a permission request"},` +
			`"text":{"type":"string","description":"only for the part of the owner's message about this topic, or for what their words mean where only this conversation explains them: in their voice and language"}` +
			`},"required":["session"]}`,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			thread, err := threadFor(ctx, ToolSessionMessage)
			if err != nil {
				return "", err
			}
			var s sending
			if err := agent.Decode(ToolSessionMessage, raw, &s); err != nil {
				return "", err
			}
			title, outcome, err := thread.Send(ctx, s.Session, s.Text, s.MessageID, s.Own)
			if err != nil {
				return "", err
			}
			if s.MessageID != "" {
				// An answer to a message of a session hands nothing new on:
				// the owner heard already that their answer arrived, when
				// they gave it, and the session's result follows. So the
				// thread says nothing of its own about it, also no note that
				// it has nothing to say, see agent.Silent.
				agent.Silent(ctx)
				return fmt.Sprintf("Answered message %s of %q: %s. The owner was told already that their answer arrived: end your answer without a word about it, the session's result follows.", s.MessageID, title, outcome), nil
			}
			// The session answers the question: what the thread says itself
			// is an acknowledgement of receipt at most, never a second answer
			// that the session result then repeats, see agent.Handed.
			agent.Handed(ctx)
			return fmt.Sprintf("Handed to %q: %s. Say one short acknowledgement of receipt to the owner now, in their language, and end your answer.", title, outcome), nil
		},
	}, {
		Name: ToolSessionNew,
		Description: "Start a new session for a new topic with what the owner said as its first message, and return its ID: " +
			"it works on it in the background with all the tools of the owner's agent, and sees nothing of this thread. " +
			"Use for a distinct concrete concern even in the same project, not for an identifiable continuation or return; clarify unclear references first. " +
			"Split multi-issue messages. Include only the new concern and minimal relevant earlier context in the owner's voice, never a full conversation dump. " +
			"Leave out text only when all the owner's words since your last answer belong to this new concern, word for word.",
		Schema: `{"type":"object","properties":{` +
			`"text":{"type":"string","description":"only for the part of the owner's message about the new topic, or for what their words mean where only this conversation explains them: in their voice and language"},` +
			`"directory":{"type":"string","description":"the absolute project directory of the session — always set this when the owner names a project path so concurrent sessions on the same directory serialize safely; leave it out for your workspace"},` +
			`"agent":{"type":"string","description":"the ID of the agent the session runs as, of those listed; leave it out for yourself"}` +
			`},"required":[]}`,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			thread, err := threadFor(ctx, ToolSessionNew)
			if err != nil {
				return "", err
			}
			var s starting
			if err := agent.Decode(ToolSessionNew, raw, &s); err != nil {
				return "", err
			}
			id, err := thread.Start(ctx, s.Text, s.Directory, s.Agent)
			if err != nil {
				return "", err
			}
			// The new session answers the concern, see ToolSessionMessage: the
			// thread adds an acknowledgement at most.
			agent.Handed(ctx)
			// The ID, as its description promises: as the thread is told it
			// (session.handle), so that its agent and the front ends can tell
			// which session a part of the thread started.
			return "Work started in the background in session " + id[:min(len(id), 8)] + ". Say one short acknowledgement of receipt to the owner now, in their language, and end your answer.", nil
		},
	}, {
		Name: ToolSearchThread,
		Description: "Search the whole of this conversation, also what you are no longer shown, for a word or phrase, ignoring case: " +
			"returns the messages that hold it, with when they were written. Use it only when the owner refers to something you are not shown.",
		Schema: `{"type":"object","properties":{` +
			`"query":{"type":"string","description":"the word or phrase to look for"}` +
			`},"required":["query"]}`,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			thread, err := threadFor(ctx, ToolSearchThread)
			if err != nil {
				return "", err
			}
			var s searching
			if err := agent.Decode(ToolSearchThread, raw, &s); err != nil {
				return "", err
			}
			return thread.Search(ctx, s.Query)
		},
	}, {
		Name: ToolSessionState,
		Description: "Tell what a session from the list does now, to find out why it does not finish or answer: " +
			"whether an answer is on its way and since when, which tools run in it and since when, its background jobs, delegated tasks, " +
			"the messages queued for it, the question it waits for, and how its last answer ended.",
		Schema: `{"type":"object","properties":{` +
			`"session":{"type":"string","description":"the handle of the session, as the list names it"}` +
			`},"required":["session"]}`,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			thread, err := threadFor(ctx, ToolSessionState)
			if err != nil {
				return "", err
			}
			var s stating
			if err := agent.Decode(ToolSessionState, raw, &s); err != nil {
				return "", err
			}
			return thread.State(ctx, s.Session)
		},
	}, {
		Name: ToolSessionStop,
		Description: "Stop, only when the owner asks for it, a background job of a session, or without job the answer on its way there with its delegated tasks: " +
			"the messages queued for it are answered next. Returns what was stopped.",
		Schema: `{"type":"object","properties":{` +
			`"session":{"type":"string","description":"the handle of the session, as the list names it"},` +
			`"job":{"type":"integer","description":"the number of the background job to stop, as session_status names it; leave it out to stop the answer on its way"}` +
			`},"required":["session"]}`,
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			thread, err := threadFor(ctx, ToolSessionStop)
			if err != nil {
				return "", err
			}
			var s stopping
			if err := agent.Decode(ToolSessionStop, raw, &s); err != nil {
				return "", err
			}
			return thread.Stop(ctx, s.Session, s.Job)
		},
	}}
}

// threadFor returns what tool hands messages on with under ctx, and fails
// outside the thread.
func threadFor(ctx context.Context, tool string) (Thread, error) {
	thread := ThreadOf(ctx)
	if thread == nil {
		return nil, fmt.Errorf("%s is for the thread alone", tool)
	}
	return thread, nil
}

// inThread returns the agent of the thread for the owner's agent bot of
// cfg, where ctx is of the thread: its prompt is that of the thread, and its
// tools are the thread's, and those the owner allows it alone, which the
// sessions do not get. Elsewhere it returns bot.
func inThread(ctx context.Context, bot *agent.Agent, cfg config.Config) *agent.Agent {
	if ThreadOf(ctx) == nil {
		return bot
	}
	project := "your workspace"
	if directory := workdir.Of(ctx); directory != "" {
		project = strconv.Quote(directory)
	}
	window := config.Span(cfg.ThreadSessions())
	// A tool the owner allowed for the thread alone is no work to hand on:
	// the thread runs it itself, like the commands of the node.
	tools := threadTools(window)
	own, board := false, false
	var workerTools []string
	for _, t := range bot.Tools() {
		if t.Name == ToolUserQuestion ||
			t.Name == "memory_load" || t.Name == "memory_add" || t.Name == "memory_forget" ||
			t.Name == "schedule_read" || t.Name == "schedule_update" {
			// The thread asks the owner directly and handles explicit memory and schedule requests directly.
			tools = append(tools, t)
			continue
		}
		if t.ThreadOnly {
			tools = append(tools, t)
			// The tools of the board are the thread's, but putting a ticket
			// on it is handing work on, not running a command itself.
			if t.Name == ToolTicketCreate {
				board = true
			} else if t.Name != ToolTicketComment && t.Name != ToolBoardRead {
				own = true
			}
			continue
		}
		workerTools = append(workerTools, t.Name)
	}
	prompt := fmt.Sprintf(threadPrompt, cfg.Name, window, int(ThreadWindow.Hours()))
	if len(workerTools) > 0 {
		slices.Sort(workerTools)
		prompt += "Background sessions started with " + ToolSessionNew + " have these tools: " + strings.Join(workerTools, ", ") + ". Never tell the owner a capability is unavailable when a background session has a tool for it: hand the request to a session with " + ToolSessionNew + ". "
	}
	if board {
		prompt += threadBoardHint
	}
	if own {
		// The hint speaks of the thread's own tools: without one it would
		// name tools that are not there.
		prompt += threadCommandsHint
	}
	prompt += fmt.Sprintf(threadDirectoryHint, project) + ownerStyle + machineHint(today())
	return bot.WithSystem(prompt).WithTools(tools...)
}
