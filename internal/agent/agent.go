// Package agent turns an LLM into a conversational agent with per-context
// memory that can use tools on the way to its answer.
package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ouroboros/internal/chat"
	"ouroboros/internal/presentation"
)

// emptyNote is what a model that answered with nothing at all is told.
const emptyNote = "[Your last message was empty, which is no answer: go on with the task, or answer with what is done and what is not.]"

// DraftHead begins what the agent remembers of an answer the model wrote
// while more came for it, which did not reach the user: the draft follows
// it, and what came follows the draft.
const DraftHead = "[Not from the owner: you wrote the draft answer below, but more arrived meanwhile (following this message), so the draft did not reach the owner. Write ONE updated answer that addresses ALL topics and EVERY newly arrived message or completed background result below; update or remove any stale status from the draft (such as saying a task is still running once its result has arrived). Only your new answer reaches the owner.]\n\n"

const (
	maxContexts = 256 // conversations kept in memory
	maxRounds   = 100 // LLM calls per answer; stops an agent that keeps calling tools, unless WithMaxRounds sets another
	// askRounds are the LLM calls after which the LLM is told to ask the
	// user rather than search on, if it has not found what it looks for:
	// what it is to look for may not be clear, and the user knows.
	askRounds = 15
	// maxRepeats is how often in a row the LLM may ask for the same call of
	// a tool: one more gives the same result and is not run.
	maxRepeats = 2
	// maxParallelTools bounds how many concurrent-safe tool calls run at the
	// same time within one round.
	maxParallelTools = 8

	// A conversation is cut once it has more than maxHistory messages or
	// maxHistoryBytes, and then down to keptHistory messages and
	// keptHistoryBytes. Cut in steps, its start stays the same from one
	// answer to the next until the next cut, and so does what the provider
	// cached of it. As a cut costs that cache, it is only made when it
	// leaves at most half, or beyond hugeHistoryBytes.
	maxHistory       = 80
	maxHistoryBytes  = 256 << 10
	keptHistory      = 40
	keptHistoryBytes = 128 << 10
	hugeHistoryBytes = 1 << 20
	// maxImages is how many pictures a conversation keeps, the last ones
	// the tools showed. They count for none of the bytes above: a single
	// picture would cut all that came before it.
	maxImages = 8

	// Budget is how many bytes the results of tools of one answer may have
	// before the LLM is told with every call how much it gathered, and the
	// tools are to give back less: see Spent.
	Budget = 128 << 10

	// minRepeated is how many bytes of lines a result of a tool has to repeat
	// of an earlier result of the same answer before they are left out of it.
	minRepeated = 1 << 10

	// abandoned ends an answer that failed or was stopped in the history, so
	// that the next message does not follow tool results.
	abandoned = "[This answer broke off here, before it was given. " +
		"The work above is done: go on from it when you are asked again.]"
)

// ErrTooManyToolCalls is the error of an answer that was given up because the
// LLM kept asking for tools.
var ErrTooManyToolCalls = errors.New("agent: gave up after too many tool calls")

// LLM generates a reply for a conversation or asks for tools to be run.
// chat.Client implements it; another provider has to translate to and from
// the OpenAI message types.
type LLM interface {
	Complete(ctx context.Context, model string, msgs []chat.Message, tools []chat.Tool) (chat.Message, error)
}

// Step reports a tool call: once when it starts and again, with Done set,
// when its result is in, together with how long the call took.
type Step struct {
	// ID identifies the archived tool call.
	ID     string
	Tool   string
	Args   json.RawMessage
	Done   bool
	Result string
	Err    error
	Took   time.Duration
	// Remark is what the tool said of the call for the owner, see Remark.
	Remark string
}

// Call reports a call of the LLM: once when it starts and again, with Done
// set, when it has ended, with how long it took and whether it ended in a
// text, in calls of tools or in an error. Content is the text the LLM sent,
// also along with calls of tools. Sent is how many bytes of messages and
// tools the call sent the LLM, as JSON: what an answer costs grows with it.
// Tokens and Cached are what the API said of the call that has ended: the
// tokens it was sent, and how many of them it had cached. 0 if it did not say.
// Thought is how many bytes the LLM thought before it wrote, which go back
// with the calls after it.
type Call struct {
	Sent    int
	Tokens  int
	Cached  int
	Output  int
	CostUSD *float64
	InPlan  bool
	Thought int
	// Via is what answered instead of the access and the model of the agent,
	// and Instead why those could not: see chat.Message.
	Via, Instead string
	// Retried is why the call was asked again, each time, see
	// chat.Message; "" if it was not.
	Retried string
	// Effort is what the API took of the effort, see chat.Message.
	Effort    chat.Took
	Done      bool
	Took      time.Duration
	ToolCalls int
	Content   string
	Err       error
}

// Observer is told what an agent does on the way to an answer. Either field
// may be nil.
type Observer struct {
	Diagnostic func(Diagnostic)
	Step       func(Step) // every tool call
	Call       func(Call) // every call of the LLM
	// Draft is told of an answer the model wrote that is not the answer, as
	// more came for it meanwhile: the model writes the answer anew.
	Draft func(text string)
}

type (
	contextKey         struct{}
	observerKey        struct{}
	spentKey           struct{}
	steeringKey        struct{}
	messageSteeringKey struct{}
	inputMessagesKey   struct{}
	ownerKey           struct{}
	answerKey          struct{}
	imagesKey          struct{}
	remarkKey          struct{}
	roundsKey          struct{}
	callHandedKey      struct{}
	keptKey            struct{}
)

// WithMaxRounds returns a context under which an answer makes at most n calls
// of the LLM instead of the default of 100. n < 1 changes nothing.
func WithMaxRounds(ctx context.Context, n int) context.Context {
	if n < 1 {
		return ctx
	}
	return context.WithValue(ctx, roundsKey{}, n)
}

// roundsOf is how many calls of the LLM the answer under ctx may make.
func roundsOf(ctx context.Context) int {
	if n, ok := ctx.Value(roundsKey{}).(int); ok {
		return n
	}
	return maxRounds
}

// warnAfter is the call after which the LLM is told how many it has left.
func warnAfter(limit int) int { return limit * 4 / 5 }

// remark is what a tool says of its call for the owner.
type remark struct {
	mu   sync.Mutex
	text string
}

// Remark gives the owner a short remark on the call of the tool that ctx is
// run for, which is shown with how it ended: the size a picture was shown
// in, say. The LLM is not told it. A later remark replaces an earlier one,
// and outside of a call it goes nowhere: Remark reports false then.
func Remark(ctx context.Context, text string) bool {
	r, ok := ctx.Value(remarkKey{}).(*remark)
	if !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text = text
	return true
}

// shownImages are the pictures a call of a tool shows the LLM.
type shownImages struct {
	mu     sync.Mutex
	images []chat.Image
}

// keptMessages collects messages a single tool call asks the answer to keep,
// so concurrent calls commit them in their original ToolCalls order.
type keptMessages struct {
	mu   sync.Mutex
	msgs []chat.Message
}

// Show makes the LLM see images along with the result of the call of a tool
// that ctx is run for: the result says in words what they are. It reports
// false outside of a call, where they would go nowhere.
func Show(ctx context.Context, images ...chat.Image) bool {
	s, ok := ctx.Value(imagesKey{}).(*shownImages)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.images = append(s.images, images...)
	return true
}

// Answer is what lasts as long as one answer of an agent: what its tools
// keep from one call to the next, like the task its messages to peers
// belong to, and a context that ends with the answer, however it ends.
type Answer struct {
	reports  reports
	values   sync.Map
	ctx      context.Context
	ended    atomic.Bool  // by End
	handoffs atomic.Int64 // by Handed, see handed
	mixed    atomic.Bool  // a tool did more than hand on, see Handed
	quiet    atomic.Bool  // by Silent, see silent
	// kept is what the tools of the round keep, see Keep.
	keptMu sync.Mutex
	kept   []chat.Message
}

// End makes the answer of ctx end once the tools of its round ran, without a
// further call of the LLM: what they did is all of it, and it answers "".
// What the user said meanwhile is still taken, by a further call. It reports
// whether ctx is of an answer.
func End(ctx context.Context) bool {
	a := AnswerOf(ctx)
	if a == nil {
		return false
	}
	a.ended.Store(true)
	return true
}

// ackBytes is how much text passes as an acknowledgement of receipt of work
// a tool handed on, see Handed.
const ackBytes = 200

// acknowledgement reports whether text passes as an acknowledgement of
// receipt: nothing, or a line or two of at most ackBytes bytes. A complete
// answer, which what the tool handed the work to would give a second time,
// does not.
func acknowledgement(text string) bool {
	text = strings.TrimSpace(text)
	return len(text) <= ackBytes && strings.Count(text, "\n") < 2
}

// Handed marks the answer of ctx as one whose question its tools handed on
// to something that answers it, as a session does. What the answer says
// itself after that is an acknowledgement of receipt at most: a complete
// answer is not said, and the answer ends, since the thing the question was
// handed to would give it a second time. A tool that did something besides
// hand on, like searching this conversation for another part of the message,
// gives the answer something of its own to say, which is said. It reports
// whether ctx is of an answer.
func Handed(ctx context.Context) bool {
	a := AnswerOf(ctx)
	if a == nil {
		return false
	}
	a.handoffs.Add(1)
	if h, ok := ctx.Value(callHandedKey{}).(*atomic.Bool); ok {
		h.Store(true)
	}
	return true
}

// handed reports whether a tool of this answer handed its question on and
// nothing took that back, see Handed and clearHanded.
func (a *Answer) handed() bool { return a.handoffs.Load() > 0 }

// onlyHanded reports whether the answer did nothing but hand its question
// on: only such an answer is held to an acknowledgement, see Handed.
func (a *Answer) onlyHanded() bool { return a.handed() && !a.mixed.Load() }

// clearHanded makes the answer speak for itself again: what it took in
// meanwhile, a result of a job or a word of the owner, is what it answers
// now, and what it says is no early answer to the question its tools handed
// on, see Handed. It may say an acknowledgement again of what its tools hand
// on next, see Silent.
func (a *Answer) clearHanded() {
	a.handoffs.Store(0)
	a.quiet.Store(false)
}

// Silent marks the answer of ctx as one whose question its tools handed on
// and of which it says nothing of its own, not even an acknowledgement of
// receipt: what it answers is read where the question was handed to, as when
// the owner answered a question a session asked. A further tool of the
// answer that did something besides hand on gives it something of its own to
// say all the same, see Handed. It reports whether ctx is of an answer.
func Silent(ctx context.Context) bool {
	a := AnswerOf(ctx)
	if a == nil {
		return false
	}
	a.quiet.Store(true)
	a.handoffs.Add(1)
	if h, ok := ctx.Value(callHandedKey{}).(*atomic.Bool); ok {
		h.Store(true)
	}
	return true
}

// silent reports whether the answer says nothing of its own, see Silent.
func (a *Answer) silent() bool { return a.quiet.Load() }

// AnswerOf returns the answer a tool is run for under ctx, nil outside of
// one.
func AnswerOf(ctx context.Context) *Answer {
	a, _ := ctx.Value(answerKey{}).(*Answer)
	return a
}

// Value returns what the answer keeps under key: what make returns the
// first time it is asked for.
func (a *Answer) Value(key any, make func() any) any {
	if v, ok := a.values.Load(key); ok {
		return v
	}
	v, _ := a.values.LoadOrStore(key, make())
	return v
}

// Context ends when the answer does: given, failed or stopped. The context
// of a call of a tool may end before.
func (a *Answer) Context() context.Context { return a.ctx }

// WithSteering returns a context under which an answer takes what its user
// says while it is on its way: Run calls steer once the tools of a round of
// its loop ran, and what steer returns follows their results as messages of
// the user, before the next call of the LLM. They go at the end of the
// conversation and are remembered there, so what the provider cached of it
// stays as it is.
func WithSteering(ctx context.Context, steer func() []string) context.Context {
	return context.WithValue(ctx, steeringKey{}, steer)
}

// ErrNoOwner means that nobody is there to be asked: the conversation is
// not one of the owner in a session.
var ErrNoOwner = errors.New("there is no owner to ask in this conversation")

// WithOwner returns a context under which a tool can ask the owner of the
// conversation a question: ask is handed the question, as the tool wrote it,
// and returns what the owner answered once they did. It ends with the error
// of the context it is given when that ends first.
func WithOwner(ctx context.Context, ask func(ctx context.Context, question json.RawMessage) (string, error)) context.Context {
	return WithOwnerReply(ctx, func(ctx context.Context, question json.RawMessage) (OwnerReply, error) {
		text, err := ask(ctx, question)
		return OwnerReply{Text: text}, err
	})
}

// AskOwner asks the owner of the conversation of ctx question and waits for
// the answer: see WithOwner. Without an owner to ask it fails with
// ErrNoOwner.
func AskOwner(ctx context.Context, question json.RawMessage) (string, error) {
	reply, err := AskOwnerReply(ctx, question)
	return reply.Text, err
}

// CanAskOwner reports whether a question to the owner under ctx reaches
// someone, see WithOwner: false where AskOwner fails with ErrNoOwner.
func CanAskOwner(ctx context.Context) bool {
	ask, ok := ctx.Value(ownerKey{}).(func(context.Context, json.RawMessage) (OwnerReply, error))
	return ok && ask != nil
}

// talkKey keeps the conversation an answer started with, see Talk.
type talkKey struct{}

// Talk is the conversation the answer of ctx started with, up to the message
// it answers, nil outside of an answer: a tool can tell from it in what
// language the owner speaks.
func Talk(ctx context.Context) []chat.Message {
	talk, _ := ctx.Value(talkKey{}).([]chat.Message)
	return talk
}

// WithoutOwner returns a context under which nobody is asked: AskOwner fails
// with ErrNoOwner, whatever ctx had. It is for work the owner does not
// follow, like that of a helper.
func WithoutOwner(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerKey{}, nil)
}

// Steered returns what the user of the answer that ctx belongs to said since
// it was asked the last time: see WithSteering. Who is told does not hear it
// again.
func Steered(ctx context.Context) []string {
	if steer, ok := ctx.Value(messageSteeringKey{}).(func() []chat.Message); ok && steer != nil {
		var texts []string
		for _, m := range steer() {
			texts = append(texts, m.Content)
		}
		return texts
	}
	if steer, ok := ctx.Value(steeringKey{}).(func() []string); ok {
		return steer()
	}
	return nil
}

// Spent returns how many bytes the results of tools of the answer that ctx
// belongs to have so far. A tool that gives back much gives
// back less once it is beyond Budget.
func Spent(ctx context.Context) int {
	if spent, ok := ctx.Value(spentKey{}).(*atomic.Int64); ok {
		return int(spent.Load())
	}
	return 0
}

// ContextID returns the conversation a tool is run for.
func ContextID(ctx context.Context) string {
	id, _ := ctx.Value(contextKey{}).(string)
	return id
}

// Agent answers messages and remembers each conversation by context ID.
type Agent struct {
	llm        LLM
	model      string
	system     chat.Message
	tools      map[string]Tool
	list       []Tool // the tools as they were given, in their order
	specs      []chat.Tool
	sizeOf     int // of specs, as JSON
	memory     *Memory
	budgets    Budgets
	extensions extensions
}

// Memory keeps conversations by context ID. It may outlive the agent that
// has it: an agent built anew with the same memory goes on with them.
type Memory struct {
	mu            sync.Mutex
	clock         uint64
	active        map[string]*answerLock
	conversations map[string]*conversation
}

// NewMemory returns a memory that knows no conversation yet.
func NewMemory() *Memory {
	return &Memory{conversations: map[string]*conversation{}}
}

type conversation struct {
	// notes are what the user told since the last answer without asking,
	// see Agent.Note: the next answer starts with them.
	notes      []chat.Message
	lastUsed   uint64
	inspected  bool
	inspection Inspection
	msgs       []chat.Message
}

// New returns an agent that answers with model as told by the system prompt
// and may use tools.
func New(llm LLM, model, system string, tools ...Tool) *Agent {
	a := &Agent{
		llm:     llm,
		model:   model,
		system:  chat.Message{Role: "system", Content: system},
		tools:   map[string]Tool{},
		list:    slices.Clone(tools),
		memory:  NewMemory(),
		budgets: defaultBudgets(),
	}
	for _, t := range tools {
		a.tools[t.Name] = t
		a.specs = append(a.specs, chat.NewTool(t.Name, t.Description, t.Schema))
	}
	specs, _ := json.Marshal(a.specs) // texts and JSON: cannot fail
	a.sizeOf = len(specs)
	return a
}

// WithMemory makes the agent remember its conversations in m instead of a
// memory of its own, and returns it. It is for an agent that replaces
// another: given the memory of that one, it knows what it was told.
func (a *Agent) WithMemory(m *Memory) *Agent {
	a.memory = m
	return a
}

// WithSystem returns a copy with a system prompt for one answer. Memory and
// immutable tool definitions are shared; concurrent conversations are unaffected.
func (a *Agent) WithSystem(system string) *Agent {
	copy := *a
	copy.system = chat.Message{Role: "system", Content: system}
	return &copy
}

// WithLLM returns a copy that answers with model through llm, for one
// answer. Memory, the system prompt and the tools are shared.
func (a *Agent) WithLLM(llm LLM, model string) *Agent {
	copy := *a
	copy.llm, copy.model = llm, model
	return &copy
}

// WithTools returns a copy that may use tools alone, for one answer. Memory
// and the system prompt are shared; concurrent conversations are unaffected.
func (a *Agent) WithTools(tools ...Tool) *Agent {
	copy := *New(a.llm, a.model, a.system.Content, tools...)
	copy.memory, copy.budgets, copy.extensions = a.memory, a.budgets, a.extensions
	return &copy
}

// WithContextWindow returns a copy whose history and tool-result budgets are
// derived from tokens (the active model's context window in tokens). Values
// <= 0 use the default budgets.
func (a *Agent) WithContextWindow(tokens int) *Agent {
	copy := *a
	copy.budgets = BudgetsForContext(tokens)
	return &copy
}

// Budgets returns the history and tool-result budgets active for this agent.
func (a *Agent) Budgets() Budgets {
	return a.budgets.normalize()
}

// Tools returns the tools the agent was built with, in their order.
func (a *Agent) Tools() []Tool { return slices.Clone(a.list) }

// Prompt returns what the agent sends with every call of the LLM before the
// conversation: its system prompt and its tools.
func (a *Agent) Prompt() (system string, tools []chat.Tool) {
	return a.system.Content, slices.Clone(a.specs)
}

// Respond answers text within the conversation contextID.
func (a *Agent) Respond(ctx context.Context, contextID, text string) (string, error) {
	return a.Run(ctx, contextID, text, Observer{})
}

// Run is like Respond and reports every call of the LLM and every tool call
// to observe.
func (a *Agent) Run(ctx context.Context, contextID, text string, observe Observer) (reply string, answerErr error) {
	ctx = presentation.Ensure(ctx)
	release, err := a.memory.acquire(ctx, contextID)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, end := context.WithCancel(ctx)
	defer end() // after the hooks that are told how the answer ended
	answer := &Answer{ctx: ctx}
	ctx = context.WithValue(ctx, answerKey{}, answer)
	ctx = chat.WithSession(context.WithValue(ctx, contextKey{}, contextID), contextID)
	if observe.Step != nil {
		step := observe.Step
		var stepMu sync.Mutex
		observe.Step = func(s Step) {
			stepMu.Lock()
			defer stepMu.Unlock()
			step(s)
		}
	}
	ctx = context.WithValue(ctx, observerKey{}, observe)
	spent := &atomic.Int64{}
	ctx = context.WithValue(ctx, spentKey{}, spent)
	budgets := a.budgets.normalize()
	ctx = context.WithValue(ctx, budgetKey{}, budgets.ToolBudget)
	// What the user told meanwhile without asking comes before what it asks.
	history := append(a.memory.history(contextID), a.memory.noted(contextID)...)
	asked := len(history) // where this answer starts
	input, ok := ctx.Value(inputMessagesKey{}).([]chat.Message)
	if !ok {
		input = []chat.Message{{Role: "user", Content: text, Source: chat.MessageSourceFrom(ctx)}}
	}
	history = append(history, copyMessages(input)...)
	ctx = context.WithValue(ctx, talkKey{}, copyMessages(history))
	processing := Processing{Model: a.llm, ModelName: a.model, Conversation: Conversation{ID: contextID}, Budgets: budgets}
	var contributions, events []chat.Message
	var diagMu sync.Mutex
	var diagnostics []Diagnostic
	recordDiagnostic := func(d Diagnostic) {
		diagMu.Lock()
		diagnostics = append(diagnostics, d)
		diagMu.Unlock()
		if observe.Diagnostic != nil {
			observe.Diagnostic(d)
		}
	}
	ctx = context.WithValue(ctx, diagnosticKey{}, recordDiagnostic)
	emit := func(m chat.Message) error {
		events = append(events, copyMessages([]chat.Message{m})[0])
		if p := a.extensions.provider; p != nil && p.Observe != nil {
			if err := p.Observe(ctx, processing, copyMessages([]chat.Message{m})[0]); err != nil {
				return fmt.Errorf("context provider %s observe: %w", p.Name, err)
			}
		}
		return nil
	}
	defer func() {
		for _, h := range a.extensions.hooks {
			if h.After != nil {
				if err := h.After(ctx, AnswerOutcome{processing, copyMessages(events), reply, answerErr}); err != nil {
					recordDiagnostic(Diagnostic{h.Name, "after", err})
				}
			}
		}
		snapshot, _ := a.Inspection(contextID)
		diagMu.Lock()
		snapshot.Diagnostics = slices.Clone(diagnostics)
		diagMu.Unlock()
		snapshot.Err = answerErr
		a.inspect(contextID, snapshot)
	}()

	// An answer that fails is remembered as far as it got: asked again, the
	// LLM goes on from there instead of starting over. Why it failed is not
	// part of it: a peer must not learn the cause from a later answer.
	abandon := func(err error) (string, error) {
		a.memory.rememberWith(contextID, Abandon(history), budgets)
		return "", err
	}
	for _, m := range history[asked:] {
		if err := emit(m); err != nil {
			return abandon(err)
		}
	}
	for _, h := range a.extensions.hooks {
		if h.Before != nil {
			extra, err := h.Before(ctx, Preparation{processing, copyMessages(append([]chat.Message{a.system}, history...)), copyMessages(contributions)})
			if err != nil {
				return abandon(fmt.Errorf("answer hook %s before: %w", h.Name, err))
			}
			for _, m := range extra {
				if m.Role != "system" && m.Role != "user" {
					return abandon(fmt.Errorf("answer hook %s: context must have system or user role", h.Name))
				}
				if len(m.ToolCalls) > 0 || m.ToolCallID != "" {
					return abandon(fmt.Errorf("answer hook %s: context cannot contain tool calls", h.Name))
				}
			}
			contributions = append(contributions, copyMessages(extra)...)
		}
	}
	// Deliver only at round boundaries, never between a tool call and its
	// result. Completion is channel-driven; there is no timer or LLM polling.
	report := func() (bool, error) {
		texts := AnswerOf(ctx).reported()
		for _, text := range texts {
			said := chat.Message{Role: "user", Content: text}
			if err := emit(said); err != nil {
				return false, err
			}
			spent.Add(int64(len(text)))
			history = append(history, said)
		}
		if len(texts) > 0 {
			// The answer is about what was delivered now: see clearHanded.
			answer.clearHanded()
		}
		return len(texts) > 0, nil
	}
	nudged := false // an empty message was answered with emptyNote
	limit := roundsOf(ctx)
	for round := range limit {
		// An answer that was stopped while a tool ran asks the LLM no more.
		if err := ctx.Err(); err != nil {
			return abandon(err)
		}
		msgs := sent(ctx, append([]chat.Message{a.system}, history...))
		if note := notes(round, limit, int(spent.Load()), budgets.ToolBudget); note != "" && msgs[len(msgs)-1].Role == "tool" {
			msgs = append(msgs, chat.Message{Role: "user", Content: note})
		}
		if p := a.extensions.provider; p != nil {
			prepared, err := p.Prepare(ctx, Preparation{processing, copyMessages(msgs), copyMessages(contributions)})
			if err == nil {
				err = validatePrepared(a.system, prepared)
			}
			if err != nil {
				err = fmt.Errorf("context provider %s prepare: %w", p.Name, err)
				a.inspect(contextID, Inspection{Err: err})
				return abandon(err)
			}
			msgs = copyMessages(prepared)
		} else if len(contributions) > 0 {
			msgs = append(append([]chat.Message{a.system}, copyMessages(contributions)...), msgs[1:]...)
		}
		if err := ctx.Err(); err != nil {
			return abandon(err)
		}
		msgs = compactForModel(chat.MessagesForModel(msgs))
		a.inspect(contextID, Inspection{Messages: msgs, Tools: a.specs})
		sent := 0
		if observe.Call != nil {
			b, _ := json.Marshal(msgs) // texts and JSON: cannot fail
			sent = len(b) + a.sizeOf
			observe.Call(Call{Sent: sent})
		}
		start := time.Now()
		msg, err := a.llm.Complete(ctx, a.model, msgs, a.specs)
		if err == nil {
			msg.PresentationID = presentation.Next(ctx)
		}
		if observe.Call != nil {
			observe.Call(Call{Sent: sent, Tokens: msg.Usage.Prompt, Cached: msg.Usage.Cached, Output: msg.Usage.Output, CostUSD: msg.Usage.CostUSD, InPlan: msg.Usage.InPlan, Thought: len(msg.Reasoning), Via: msg.Via, Instead: msg.Instead, Retried: strings.Join(msg.Retried, "; "), Effort: msg.Effort, Done: true, Took: time.Since(start),
				ToolCalls: len(msg.ToolCalls), Content: msg.Content, Err: err})
		}
		if err != nil {
			return abandon(err)
		}
		msg.Role = "assistant"
		msg.Source = chat.MessageSource{}
		// What the user said while the model wrote its answer would come
		// as a second answer after it: the model writes one instead, which
		// takes in both, and what it wrote is told to it as a draft.
		if len(msg.ToolCalls) == 0 && strings.TrimSpace(msg.Content) != "" {
			if steered := steeredMessages(ctx); len(steered) > 0 {
				if observe.Draft != nil {
					observe.Draft(msg.Content)
				}
				for _, m := range append([]chat.Message{{Role: "user", Content: DraftHead + msg.Content}}, steered...) {
					if err := emit(m); err != nil {
						return abandon(err)
					}
					history = append(history, m)
				}
				// The next answer is about what the owner said meanwhile:
				// see clearHanded.
				answer.clearHanded()
				continue
			}
		}
		// An answer whose tools handed its question on says an
		// acknowledgement of receipt at most: what it would answer itself
		// would be given a second time by what the question was handed to,
		// see Handed. An answer that is silent says not even that, see
		// Silent. What the owner said meanwhile is taken all the same.
		if len(msg.ToolCalls) == 0 && answer.onlyHanded() && (answer.silent() || !acknowledgement(msg.Content)) {
			if delivered, err := report(); err != nil {
				return abandon(err)
			} else if delivered {
				continue
			}
			a.memory.rememberWith(contextID, history, budgets)
			return "", nil
		}
		// The tools run with the arguments as the model wrote them, so that
		// the one that gets what cannot be read says what is wrong with them.
		// What is remembered and shown is a message a server can read again:
		// no round after this one fails for arguments that are no object, see
		// argumentsAsObjects.
		calls := msg.ToolCalls
		msg.ToolCalls = argumentsAsObjects(calls)
		history = append(history, msg)
		if err := emit(msg); err != nil {
			return abandon(err)
		}
		// A model that says nothing at all, as small ones do after a long
		// result, is asked once to go on: nothing is no answer.
		if len(msg.ToolCalls) == 0 && strings.TrimSpace(msg.Content) == "" && !nudged && !answer.handed() {
			nudged = true
			history = append(history, chat.Message{Role: "user", Content: emptyNote})
			continue
		}
		if len(msg.ToolCalls) == 0 {
			// A job may have finished while the model was answering. Let it
			// account for that result before ending the answer.
			if delivered, err := report(); err != nil {
				return abandon(err)
			} else if delivered {
				continue
			}
			a.memory.rememberWith(contextID, history, budgets)
			return msg.Content, nil
		}
		before := history[asked : len(history)-1]
		toolCtx := withInputImages(ctx, history)
		commit := func(call chat.ToolCall, out callOutcome) error {
			result := out.result
			if out.ran {
				result = once(result, history)
				// A tool that did not hand the question on did something
				// of the answer's own, see Handed.
				if !out.handed {
					answer.mixed.Store(true)
				}
				answer.addKept(out.kept...)
			}
			if err := emit(result); err != nil {
				return err
			}
			// Instructions are read as they are now: eliding what an
			// earlier result of the answer has could hide the section that
			// changed, though the tool gives the current text.
			if !a.tools[call.Function.Name].Verbatim {
				result.Content = unrepeated(result.Content, history[asked:])
			}
			spent.Add(int64(len(result.Content)))
			history = append(history, result)
			return nil
		}
		for i := 0; i < len(calls); {
			end := i + 1
			if a.tools[calls[i].Function.Name].Concurrent {
				for end < len(calls) && a.tools[calls[end].Function.Name].Concurrent {
					end++
				}
			}
			outcomes := a.runBatch(toolCtx, calls[i:end], before)
			for k, call := range calls[i:end] {
				if err := commit(call, outcomes[k]); err != nil {
					return abandon(err)
				}
			}
			i = end
		}
		// What the tools kept follows all results: none may stand between
		// a call and its result.
		for _, m := range AnswerOf(ctx).takeKept() {
			if err := emit(m); err != nil {
				return abandon(err)
			}
			history = append(history, m)
		}
		delivered, err := report()
		if err != nil {
			return abandon(err)
		}
		// What the user said meanwhile follows the results.
		steered := steeredMessages(ctx)
		for _, said := range steered {
			if err := emit(said); err != nil {
				return abandon(err)
			}
			history = append(history, said)
		}
		if len(steered) > 0 {
			// The answer is about what the owner said meanwhile: see
			// clearHanded.
			answer.clearHanded()
		}
		// A tool that ended the answer ends it here, unless another tool in
		// the same round ran non-handoff work or something came meanwhile for
		// the LLM to take.
		if answer.ended.Swap(false) && !(answer.handed() && answer.mixed.Load()) && !delivered && len(steered) == 0 {
			a.memory.rememberWith(contextID, history, budgets)
			return "", nil
		}
	}
	return abandon(ErrTooManyToolCalls)
}

// maxNotes is how many notes a conversation keeps for its next answer: of
// more, the oldest are dropped.
const maxNotes = 32

// Note makes the agent remember text as something the user of the
// conversation contextID said without asking for an answer. No LLM is called
// for it: the next answer in the conversation starts with it. The hooks are
// told of it as of an answer that is nothing but that message, so that it is
// kept where answers are, as presented with the current identity of ctx, if
// it has one: see presentation.As.
func (a *Agent) Note(ctx context.Context, contextID, text string) error {
	note := chat.Message{Role: "user", Content: text, Source: chat.MessageSourceFrom(ctx), PresentationID: presentation.Current(ctx)}
	a.memory.note(contextID, note)
	told := AnswerOutcome{Processing{Model: a.llm, ModelName: a.model, Conversation: Conversation{ID: contextID}, Budgets: a.budgets.normalize()}, []chat.Message{note}, "", nil}
	var failed error
	for _, h := range a.extensions.hooks {
		if h.After != nil {
			if err := h.After(ctx, told); err != nil {
				failed = errors.Join(failed, fmt.Errorf("answer hook %s after: %w", h.Name, err))
			}
		}
	}
	return failed
}

// note keeps msg for the next answer of the conversation contextID.
func (m *Memory) note(contextID string, msg chat.Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock++
	c := m.conversations[contextID]
	if c == nil {
		c = &conversation{}
		m.conversations[contextID] = c
	}
	c.lastUsed = m.clock
	msg.At = cmp.Or(msg.At, time.Now())
	c.notes = append(c.notes, msg)
	c.notes = c.notes[max(0, len(c.notes)-maxNotes):]
	if len(m.conversations) > maxContexts {
		m.evictOldest()
	}
}

// noted returns the notes of the conversation contextID, which are part of
// its next answer from now on.
func (m *Memory) noted(contextID string) []chat.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.conversations[contextID]
	if c == nil {
		return nil
	}
	notes := c.notes
	c.notes = nil
	return notes
}

// Abandon returns the conversation msgs as it is remembered when its last
// answer failed or was stopped: as far as it got, its calls of tools that
// did not finish closed, and with a note that it broke off. An answer can
// fail between a call and its result, which the API would reject. Why it
// failed is not part of it, so that no later context leaks the cause. Nor
// are the pictures the tools showed: a model that takes none would fail with
// them again on every answer.
func Abandon(msgs []chat.Message) []chat.Message {
	msgs = slices.Clone(msgs)
	pending := []string{}
	for i, m := range msgs {
		msgs[i].Images = nil
		for _, call := range m.ToolCalls {
			pending = append(pending, call.ID)
		}
		if m.Role == "tool" {
			pending = slices.DeleteFunc(pending, func(id string) bool { return id == m.ToolCallID })
		}
	}
	for _, id := range pending {
		msgs = append(msgs, chat.Message{Role: "tool", ToolCallID: id, Content: "[This call did not finish.]"})
	}
	return append(msgs, chat.Message{Role: "assistant", Content: abandoned})
}

// notes is what the LLM is told after the results of the tools when round,
// counted from 0, is the call of the LLM and the results of the answer have
// spent bytes: "" if nothing. It goes in a message of its own after them, and
// is only sent, not remembered: the next call tells the next numbers. The
// results stay as they are remembered, and with them what the provider
// cached of the conversation.
func notes(round, limit, spent, toolBudget int) string {
	var notes []string
	if spent > toolBudget {
		notes = append(notes, gathered(spent))
	}
	// Once: an agent that knows what to do and does it, as one that builds
	// what it needs, is not kept from it with every call.
	if round == askRounds {
		notes = append(notes, searching(round))
	}
	if round >= warnAfter(limit) {
		notes = append(notes, remaining(round, limit))
	}
	return strings.Join(notes, "\n\n")
}

// remaining is what the LLM is told when round, counted from 0, is one of the
// last calls of the LLM for an answer.
func remaining(round, limit int) string {
	return fmt.Sprintf("[Not from the user: this is call %d of at most %d of the LLM for this answer. "+
		"Without an answer by then, it breaks off. Finish the work that is begun, "+
		"and answer with what is done and what is still open: asked again, you go on from there.]",
		round+1, limit)
}

// searching is what the LLM is told when round, counted from 0, is
// askRounds.
func searching(round int) string {
	return fmt.Sprintf("[Not from the user: this is call %d of the LLM for this answer. "+
		"If you are still looking for what the user means, stop searching: "+
		"tell the user in a few words what you checked and what you found, and ask what exactly they mean. "+
		"If you know what to do, go on until it is done.]", round+1)
}

// repeated returns the result of call when it is the same as each of the
// last maxRepeats calls in msgs, which the LLM asked for in a row: it is not
// run again. Otherwise it returns a message without content.
func repeated(call chat.ToolCall, msgs []chat.Message) chat.Message {
	same := 0
	for _, m := range slices.Backward(msgs) {
		if m.Role == "tool" {
			continue
		}
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			break
		}
		last := m.ToolCalls[len(m.ToolCalls)-1]
		if last.Function.Name != call.Function.Name || last.Function.Arguments != call.Function.Arguments {
			break
		}
		if same++; same == maxRepeats {
			return chat.Message{Role: "tool", ToolCallID: call.ID, Content: fmt.Sprintf(
				"error: this is the call of %s you asked for %d times in a row, with the same arguments: "+
					"it was not run again, as it would give the same. Do something else, or answer with what you have.",
				call.Function.Name, maxRepeats+1)}
		}
	}
	return chat.Message{}
}

// once returns result without the pictures history shows already: its
// content names the call they came with instead. What the LLM saw once is
// not sent twice.
func once(result chat.Message, history []chat.Message) chat.Message {
	var kept []chat.Image
	for _, image := range result.Images {
		if call := shownWith(image, history); call != "" {
			result.Content += fmt.Sprintf("\n[The picture is the same as the one shown above with the result of the call %s: it is not sent again.]", call)
			continue
		}
		kept = append(kept, image)
	}
	result.Images = kept
	return result
}

// shownWith returns the call whose result in history shows image, "" if
// none does.
func shownWith(image chat.Image, history []chat.Message) string {
	for _, m := range history {
		for _, seen := range m.Images {
			if bytes.Equal(seen.Data, image.Data) {
				return m.ToolCallID
			}
		}
	}
	return ""
}

// gathered is what the LLM is told once the results of the tools of the
// answer have n bytes, beyond Budget.
func gathered(n int) string {
	return fmt.Sprintf("[Not from the user: the results of tools of this answer have %d KiB, "+
		"and all of it is sent again with every call. Reuse results already returned; "+
		"request smaller, bounded excerpts and fetch more only where needed.]", n>>10)
}

// unrepeated is result without the runs of its lines, of minRepeated bytes
// or more, that earlier results of tools in msgs have too: the LLM still has
// those, and the answer sends them again with every call. In their place a
// line says what was left out. Empty lines go along with a run. Only the
// results of the same answer count: what came before it may be cut from the
// conversation, while the answer is kept whole.
func unrepeated(result string, msgs []chat.Message) string {
	if len(result) < minRepeated {
		return result
	}
	seen := map[string]bool{}
	for _, m := range msgs {
		if m.Role == "tool" {
			for line := range strings.Lines(m.Content) {
				if line = strings.TrimRight(line, "\r\n"); strings.TrimSpace(line) != "" {
					seen[line] = true
				}
			}
		}
	}
	if len(seen) == 0 {
		return result
	}
	lines := strings.SplitAfter(result, "\n")
	var out strings.Builder
	for i := 0; i < len(lines); {
		j, repeated := i, i
		for ; j < len(lines); j++ {
			line := strings.TrimRight(lines[j], "\r\n")
			blank := strings.TrimSpace(line) == ""
			if !blank && !seen[line] {
				break
			}
			if !blank {
				repeated = j + 1 // a run ends with a line that was seen
			}
		}
		if repeated == i {
			out.WriteString(lines[i])
			i++
			continue
		}
		// A shorter run that starts within this one ends with it: none is
		// left out if this one is not.
		run := strings.Join(lines[i:repeated], "")
		if len(run) >= minRepeated {
			fmt.Fprintf(&out, "[%d lines, %d bytes, left out: an earlier result of this answer has them]\n", repeated-i, len(run))
		} else {
			out.WriteString(run)
		}
		i = repeated
	}
	return out.String()
}

// callOutcome is what one tool call produced, before it is committed to the
// conversation history in the original order of msg.ToolCalls.
type callOutcome struct {
	result chat.Message
	ran    bool
	handed bool
	kept   []chat.Message
}

// runBatch executes a contiguous batch of tool calls. A batch of more than one
// call consists solely of Concurrent tools and runs in parallel up to
// maxParallelTools at a time, returning outcomes in the exact order of batch.
func (a *Agent) runBatch(ctx context.Context, batch []chat.ToolCall, before []chat.Message) []callOutcome {
	outcomes := make([]callOutcome, len(batch))
	if len(batch) == 1 {
		outcomes[0] = a.runOne(ctx, batch[0], before)
		return outcomes
	}
	sem := make(chan struct{}, maxParallelTools)
	var wg sync.WaitGroup
	for i, call := range batch {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			outcomes[i] = callOutcome{
				result: chat.Message{Role: "tool", ToolCallID: call.ID, Content: "error: " + ctx.Err().Error()},
				ran:    true,
			}
			continue
		}
		wg.Add(1)
		go func(idx int, c chat.ToolCall) {
			defer wg.Done()
			defer func() { <-sem }()
			outcomes[idx] = a.runOne(ctx, c, before)
		}(i, call)
	}
	wg.Wait()
	return outcomes
}

// runOne checks for a repeated call and otherwise executes call with isolated
// per-call handoff and kept-message tracking.
func (a *Agent) runOne(ctx context.Context, call chat.ToolCall, before []chat.Message) callOutcome {
	if result := repeated(call, before); result.Content != "" {
		return callOutcome{result: result}
	}
	var handed atomic.Bool
	kept := &keptMessages{}
	callCtx := context.WithValue(ctx, callHandedKey{}, &handed)
	callCtx = context.WithValue(callCtx, keptKey{}, kept)
	result := a.call(callCtx, call)
	return callOutcome{
		result: result,
		ran:    true,
		handed: handed.Load(),
		kept:   kept.msgs,
	}
}

// call runs one tool call and returns its result as a message for the LLM.
func (a *Agent) call(ctx context.Context, call chat.ToolCall) chat.Message {
	name, args := call.Function.Name, json.RawMessage(call.Function.Arguments)
	tool, ok := a.tools[name]
	if !ok {
		tool = Tool{Name: name, Run: func(context.Context, json.RawMessage) (string, error) {
			return "", errors.New("unknown tool " + name)
		}}
	}
	shown := &shownImages{}
	content, err := invoke(context.WithValue(ctx, imagesKey{}, shown), tool, args, call.ID)
	if err != nil {
		return chat.Message{Role: "tool", ToolCallID: call.ID, Content: "error: " + err.Error()}
	}
	return chat.Message{Role: "tool", ToolCallID: call.ID, Content: content, Images: shown.images}
}

func invoke(ctx context.Context, tool Tool, args json.RawMessage, id string) (string, error) {
	observe, _ := ctx.Value(observerKey{}).(Observer)
	step := Step{ID: id, Tool: tool.Name, Args: args}
	if observe.Step != nil {
		observe.Step(step)
	}
	start := time.Now()
	said := &remark{}
	step.Result, step.Err = tool.Run(context.WithValue(ctx, remarkKey{}, said), args)
	step.Done, step.Took, step.Remark = true, time.Since(start), said.text
	if observe.Step != nil {
		observe.Step(step)
	}
	return step.Result, step.Err
}

// Conversation returns what m remembers of the conversation contextID, to go
// on with in another memory: see Restore.
func (m *Memory) Conversation(contextID string) []chat.Message { return m.history(contextID) }

// Restore makes m remember msgs as the conversation contextID, as far as it
// keeps of one.
func (m *Memory) Restore(contextID string, msgs []chat.Message) {
	if len(msgs) > 0 {
		m.remember(contextID, slices.Clone(msgs))
	}
}

// Unthink makes m forget what the LLM thought before its answers, in every
// conversation: the messages and the results of the tools stay. It is for a
// memory that goes on with another provider, which is not sent what the one
// before thought, in a form that is its own.
func (m *Memory) Unthink() { m.UnthinkExcept("") }

// UnthinkExcept clears what the LLM thought in every conversation but the
// one with the ID keep.
func (m *Memory) UnthinkExcept(keep string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, c := range m.conversations {
		if id != keep {
			unthink(c)
		}
	}
}

// UnthinkOne clears what the LLM thought in the conversation contextID.
func (m *Memory) UnthinkOne(contextID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.conversations[contextID]; ok {
		unthink(c)
	}
}

// unthink forgets what the LLM thought in c.
func unthink(c *conversation) {
	for i := range c.msgs {
		c.msgs[i].Reasoning, c.msgs[i].ReasoningField = "", ""
	}
}

// Forget makes m forget the conversation contextID.
func (m *Memory) Forget(contextID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.conversations, contextID)
}

func (m *Memory) history(contextID string) []chat.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.conversations[contextID]; ok {
		return copyMessages(c.msgs)
	}
	return nil
}

func (m *Memory) remember(contextID string, msgs []chat.Message) {
	m.rememberWith(contextID, msgs, defaultBudgets())
}

func (m *Memory) rememberWith(contextID string, msgs []chat.Message, b Budgets) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock++
	msgs = slices.Clone(trimWith(msgs, b))
	now := time.Now() // the end of the answer of the messages that have no time yet
	for i := range msgs {
		msgs[i].At = cmp.Or(msgs[i].At, now)
	}
	c := m.conversations[contextID]
	if c == nil {
		c = &conversation{}
	}
	c.lastUsed = m.clock
	c.msgs = lastImages(msgs)
	m.conversations[contextID] = c
	if len(m.conversations) > maxContexts {
		m.evictOldest()
	}
}

// trim returns the conversation msgs as it is remembered. It starts at a
// user message: a tool result without its call is rejected by the API.
//
// Beyond maxHistory messages or maxHistoryBytes it is cut: it starts at the
// first user message after which there are at most keptHistory messages and
// keptHistoryBytes, and what the LLM thought is left out of every message,
// as the LLM only needs it within an answer. The last user message stays,
// with all that followed it, even beyond those: an answer that took many tool
// calls is not forgotten as a whole. A cut that would keep more than half is
// not made below hugeHistoryBytes: it would cost the cache of all that is
// kept, to save little.
//
// Without a cut, what the LLM thought is left out once it is at least half of
// the conversation from the first message that has it on: the cache of that
// part is lost, but every later call sends less.
func trim(msgs []chat.Message) []chat.Message {
	return trimWith(msgs, defaultBudgets())
}

func trimWith(msgs []chat.Message, b Budgets) []chat.Message {
	b = b.normalize()
	size := sizes(msgs)
	start := cut(msgs, size, len(msgs), size[0])
	if len(msgs) <= b.MaxHistory && size[0] <= b.MaxHistoryBytes {
		first, thought := -1, 0
		for i, m := range msgs[start:] {
			if m.Reasoning != "" && first < 0 {
				first = start + i
			}
			thought += len(m.Reasoning)
		}
		if first >= 0 && 2*thought >= size[first] {
			return thoughtless(msgs[start:])
		}
		return msgs[start:]
	}
	bare := thoughtless(msgs)
	less := sizes(bare)
	at := cut(bare, less, b.KeptHistory, b.KeptHistoryBytes)
	if less[at] > size[0]/2 && len(msgs)-at > len(msgs)/2 && size[0] <= b.HugeHistoryBytes {
		return msgs[start:]
	}
	return bare[at:]
}

// Thoughtless returns msgs without what the LLM thought: for another access
// than the one that thought it, which is not sent it.
func Thoughtless(msgs []chat.Message) []chat.Message { return thoughtless(msgs) }

// thoughtless returns msgs without what the LLM thought.
func thoughtless(msgs []chat.Message) []chat.Message {
	msgs = slices.Clone(msgs)
	for i := range msgs {
		msgs[i].Reasoning, msgs[i].ReasoningField = "", ""
	}
	return msgs
}

// sizes returns the sizes of msgs as JSON, which leaves out their pictures:
// sizes[i] is that of msgs[i:].
func sizes(msgs []chat.Message) []int {
	sizes := make([]int, len(msgs)+1)
	for i := len(msgs) - 1; i >= 0; i-- {
		b, _ := json.Marshal(msgs[i]) // texts and JSON: cannot fail
		sizes[i] = sizes[i+1] + len(b)
	}
	return sizes
}

// lastImages returns msgs with no more than the last maxImages pictures:
// those before are left out of their messages, and msgs is not changed.
func lastImages(msgs []chat.Message) []chat.Message {
	kept := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		images := msgs[i].Images
		if kept+len(images) <= maxImages {
			kept += len(images)
			continue
		}
		msgs = slices.Clone(msgs)
		msgs[i].Images = images[len(images)-(maxImages-kept):]
		for j := range i {
			msgs[j].Images = nil
		}
		return msgs
	}
	return msgs
}

// cut returns the first user message of msgs after which there are at most
// keep messages and keepBytes, by sizes; the last one if there is none, and
// len(msgs) if there is no user message at all.
func cut(msgs []chat.Message, sizes []int, keep, keepBytes int) int {
	last := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		if last < len(msgs) && (len(msgs)-i > keep || sizes[i] > keepBytes) {
			break
		}
		last = i
	}
	return last
}

func (m *Memory) evictOldest() {
	var oldest string
	for id, c := range m.conversations {
		if oldest == "" || c.lastUsed < m.conversations[oldest].lastUsed {
			oldest = id
		}
	}
	delete(m.conversations, oldest)
}
