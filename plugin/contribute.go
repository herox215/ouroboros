package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"ouroboros/internal/chat"
	"time"

	"ouroboros/internal/agent"
	"ouroboros/internal/llm"
	"ouroboros/internal/openai"
	"ouroboros/internal/session"
)

// What a plugin contributes with Add, besides a Command.
type (
	// Tool is something the agents can do while they answer, made with
	// NewTool. Which agent gets it is the owner's choice.
	Tool = agent.Tool
	// Param is a text argument of a Tool.
	Param = agent.Param
	// Option is a setting a Tool takes, which the owner sets on the
	// settings screen: see Configurable and OptionsOf.
	Option = agent.Option
)

// NewID returns a random UUIDv4.
func NewID() string { return session.NewID() }

// NewTool returns a tool that takes params as its arguments and hands them to
// run decoded into T, whose JSON field names are the names of the params. A
// tool without arguments passes nil params and uses struct{} as T. The LLM
// reads description to decide when to call the tool, and gets what run
// returns: a returned error is handed to it as "error: ...".
func NewTool[T any](name, description string, params []Param, run func(ctx context.Context, args T) (string, error)) Tool {
	return agent.NewTool(name, description, params, run)
}

// Serving is what a plugin does as the node serves in this process: Start
// before it serves, and Stop once it stops, after the answers on their way
// ended and before the process ends or is replaced by a new build. A
// plugin that starts processes of its own stops them here: nothing else
// does, as a front end starts the same plugins without serving. Either may
// be nil.
type Serving struct {
	Start func()
	Stop  func()
}

// AskOwner asks the owner of the conversation of ctx question and waits for
// the answer, as propose_config does. A tool that changes the configuration
// asks here before it changes anything.
func AskOwner(ctx context.Context, question json.RawMessage) (string, error) {
	return agent.AskOwner(ctx, question)
}

// RunFunc is what runs a Tool: it gets the arguments of a call as JSON.
type RunFunc = agent.RunFunc

// Decode decodes the arguments raw of a call of the tool name into v, a
// pointer to a struct, and takes a number written as a string as the
// number: see agent.Decode. An argument that is no field of it is an error
// that names the fields, see agent.DecodeAll.
func Decode(name string, raw json.RawMessage, v any) error { return agent.DecodeAll(name, raw, v) }

// Configurable returns t as a tool the owner can give settings in the
// configuration, next to its name: {"tool": "read", "allow": ["~/share"]}. S
// is a struct with a JSON field for every setting the tool takes. A setting
// it does not have, or one of the wrong type, keeps the node from starting.
// with returns what runs the tool with the settings it is handed, once for
// the conversations of the owner and once for those of peers, or an error for
// settings it cannot run with. A tool that is listed by its name alone gets
// the zero S, which with has to take.
func Configurable[S any](t Tool, with func(settings S) (RunFunc, error)) Tool {
	return agent.Configurable(t, with)
}

// The kinds of an Option.
const (
	OptionText   = agent.OptionText
	OptionNumber = agent.OptionNumber
	OptionSwitch = agent.OptionSwitch
	OptionList   = agent.OptionList
)

// OptionsOf are the options of the settings S, for a Tool whose Configure is
// its own: the tags about and unset of a field say what it does and what
// holds while it is not set. See agent.OptionsOf.
func OptionsOf[S any]() []Option { return agent.OptionsOf[S]() }

// Image is a picture received from the user or shown by a Tool: its media type, like
// "image/png", and its bytes.
type Image = chat.Image

// InputImages returns the pictures from the most recent user message with
// pictures in the current tool's conversation, looking past text-only turns.
// Only pictures still retained in memory are available, never tool output or
// archived pictures. The returned slice and bytes are independent copies.
// Without a tool conversation context it returns nil.
func InputImages(ctx context.Context) []Image { return agent.InputImages(ctx) }

// ShowImage makes the LLM see images along with the result of the Tool that
// ctx is run for, which says in words what they are. It reports false
// outside of a call of a tool, where they would go nowhere. A model that
// takes no pictures fails the answer; the pictures are not kept then.
func ShowImage(ctx context.Context, images ...Image) bool { return agent.Show(ctx, images...) }

// Remark gives the owner a short remark on the call of the Tool that ctx is
// run for, which a front end shows with how the call ended: the size a
// picture was shown in, say. The LLM is not told it. It reports false
// outside of a call of a tool.
func Remark(ctx context.Context, text string) bool { return agent.Remark(ctx, text) }

// ContextID returns the conversation a Tool runs for: the ID the agent
// remembers it by, "" outside of an answer.
func ContextID(ctx context.Context) string { return agent.ContextID(ctx) }

// Provider is an API the agents can talk to: how the owner signs in to it,
// which models it has and the model the agents answer with. A plugin
// contributes it with Add, under the name of the plugin; the openai plugin
// does for OpenAI-compatible APIs. The node may have several accesses, each
// signed in by one provider, and the owner picks the model of one of them.
//
// A provider gets its own credentials and nothing else of the node: see
// Access. What it returns from Login is kept in a file of its own, apart from
// the configuration, and everything it puts under Credentials.Secret is kept
// out of the log, out of reach of the tools and of every proposal.
type Provider = llm.Provider

type (
	// Access is one access of the node as its provider sees it: its own
	// credentials, to read, and to renew when they ran out.
	Access = llm.Access
	// Credentials are what a provider keeps of an access.
	Credentials = llm.Credentials
	// Dialog is how a provider asks the owner while it signs in, on the
	// terminal and in the terminal UI alike, and Question what it asks.
	Dialog   = llm.Dialog
	Question = llm.Question
	// Models are the models of an access, as a provider lists them.
	Models = llm.Models
	// Model generates a reply for a conversation or asks for tools to be
	// run. Another provider translates to and from the OpenAI message types.
	Model = agent.LLM
	// ChatMessage and ChatTool are what a Model is asked with and answers.
	ChatMessage = chat.Message
	ChatTool    = chat.Tool
)

// What a Model does for the cache of its API is its own business: which
// parameters and headers tell the API that a call goes on from the one before
// differs from API to API. ouro gives it what it needs for that and shows
// what came of it:
//
//   - ContextID(ctx) in Complete is the conversation the call belongs to, the
//     same for every call of it. Send it the way the API wants a conversation
//     named, so that it takes the call where it cached the one before.
//   - ChatMessage.Usage of the answer says how many tokens were sent and how
//     many of them the API had cached. ouro shows it to the owner and logs it.
//   - Trace(ctx), in the debug mode of the node, takes what the call sent and
//     got: the lines that tell why a call was not cached.

// Trace returns what a Model tells the log of the node with while the node
// is in debug mode, nil while it is not: check before putting a line
// together. The lines of the providers of ouro start with "llm request: ",
// "llm prefix: ", "llm response: " and "llm answered: ". No secret of the
// node shows in them: the log replaces every one.
func Trace(ctx context.Context) func(format string, args ...any) { return chat.TraceOf(ctx) }

// Effort is how much the owner wants the model to think before it answers,
// for a Model to send the way its API takes it: one of AllEfforts, like
// "low" or "max", and "" to leave it to the model. Peers are answered with
// "". A model that does not know the effort takes the nearest it knows.
func Effort(ctx context.Context) string { return chat.EffortOf(ctx) }

// Requests keeps the last request of every conversation a Model traced, to
// say with Compare how far the next one begins like it: what the API can
// have cached of it. A Model has one; its zero value is ready to use.
//
//	if trace := plugin.Trace(ctx); trace != nil {
//		trace("llm prefix: %s", m.requests.Compare(plugin.ContextID(ctx), tools, items))
//	}
//
// items are the messages of the request as the API is sent them, each as
// JSON, and tools whatever the request sends of tools.
type Requests = openai.Sent

// TraceResponse tells trace the status and the headers of resp, which came
// after took: where a header says which machine or cache answered, that is
// where to look for it.
func TraceResponse(trace func(format string, args ...any), resp *http.Response, took time.Duration) {
	openai.TraceResponse(trace, resp, took)
}

// ErrKeyRejected is what the Login and the Models of a provider fail with
// when the API refused the key.
var ErrKeyRejected = llm.ErrKeyRejected

// ContextProvider prepares model context when explicitly selected by name.
type ContextProvider = agent.ContextProvider

// AnswerHook contributes current-answer context and observes terminal outcomes.
type AnswerHook = agent.AnswerHook
type Conversation = agent.Conversation
type Processing = agent.Processing
type Preparation = agent.Preparation
type AnswerOutcome = agent.AnswerOutcome
type Diagnostic = agent.Diagnostic
type Inspection = agent.Inspection
