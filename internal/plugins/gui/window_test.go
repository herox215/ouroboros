package gui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"ouroboros/internal/kernel"
	"ouroboros/plugin"
)

func TestInitialState(t *testing.T) {
	w := newWindow(&profile{}, "Luna")
	t.Cleanup(w.Close)
	state := w.InitialState()
	if state.Profile != "Luna" || state.Thread != "owner/"+plugin.ThreadID {
		t.Fatalf("state: %+v", state)
	}
}

// The window shows the very conversation the terminal UI shows first, with
// the same watch.
func TestOpenWatchesTheThread(t *testing.T) {
	s := &fakeSessions{past: []plugin.SessionEvent{
		{Kind: plugin.SessionMessage, Text: "hello"},
		{Kind: plugin.SessionThought, Text: "hmm"}, // not shown in the window
		{Kind: plugin.SessionAnswer, Text: "done"},
	}}
	w := testWindow(t, s)
	snapshot, err := w.Open()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.watchIDs) != 1 || s.watchIDs[0] != plugin.ThreadID {
		t.Fatalf("watched %v, want the thread", s.watchIDs)
	}
	if len(snapshot.Events) != 2 ||
		snapshot.Events[0].Kind != plugin.SessionMessage || snapshot.Events[0].Text != "hello" ||
		snapshot.Events[1].Kind != plugin.SessionAnswer || snapshot.Events[1].Text != "done" {
		t.Fatalf("events: %+v", snapshot.Events)
	}
}

// Opening again replaces the watch: the stream of the old one ends.
func TestOpenReplacesTheWatch(t *testing.T) {
	s := &fakeSessions{}
	w := testWindow(t, s)
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	if len(s.watches) != 2 {
		t.Fatalf("watches: %d", len(s.watches))
	}
	canceled(t, s.watches[0])
	if s.watches[1].Err() != nil {
		t.Fatal("the current watch was canceled")
	}
}

// What the thread tells while the window watches is passed on, in the order
// it came, without the thoughts the window has no place for.
func TestOpenStreamsWhatTheThreadTells(t *testing.T) {
	live := make(chan plugin.SessionEvent, 8)
	s := &fakeSessions{live: live}
	w := testWindow(t, s)
	batches := make(chan []Event, 8)
	w.onEmit(func(events []Event) { batches <- events })
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	live <- plugin.SessionEvent{Kind: plugin.SessionThought, Text: "hmm"}
	live <- plugin.SessionEvent{Kind: plugin.SessionSay, Text: "looking"}
	live <- plugin.SessionEvent{Kind: plugin.SessionAnswer, Text: "done"}
	got := collect(t, batches, 2)
	if got[0].Kind != plugin.SessionSay || got[0].Text != "looking" || got[1].Kind != plugin.SessionAnswer {
		t.Fatalf("events: %+v", got)
	}
}

// A flood tells in bounded passes.
func TestStreamBatches(t *testing.T) {
	live := make(chan plugin.SessionEvent, maxBatch*2)
	s := &fakeSessions{live: live}
	w := testWindow(t, s)
	batches := make(chan []Event, 8)
	w.onEmit(func(events []Event) { batches <- events })
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	for range maxBatch {
		live <- plugin.SessionEvent{Kind: plugin.SessionAnswering, Text: "x"}
	}
	got := collect(t, batches, maxBatch)
	if len(got) != maxBatch {
		t.Fatalf("events: %d", len(got))
	}
}

// The end of the live stream is told once: the page opens the thread again.
func TestStreamEndTellsOnce(t *testing.T) {
	live := make(chan plugin.SessionEvent)
	s := &fakeSessions{live: live}
	w := testWindow(t, s)
	ended := make(chan struct{}, 2)
	w.onEnded(func() { ended <- struct{}{} })
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	close(live)
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the end of the stream was not told")
	}
	select {
	case <-ended:
		t.Fatal("the end was told twice")
	case <-time.After(20 * time.Millisecond):
	}
}

// A tool that asks ouro to start anew tells the page, and the window stays:
// nothing closes, and the page opens the thread on the new node itself. Every
// restart is told, also the next one after a restart already told.
func TestRestartIsToldAndKeepsTheWindow(t *testing.T) {
	live := make(chan plugin.SessionEvent, 4)
	s := &fakeSessions{live: live}
	w := testWindow(t, s)
	told := make(chan struct{}, 4)
	w.onRestart(func() { told <- struct{}{} })
	batches := make(chan []Event, 4)
	w.onEmit(func(events []Event) { batches <- events })
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	restart := func(exe string) {
		t.Helper()
		live <- plugin.SessionEvent{Kind: plugin.SessionRestart, Text: exe}
		select {
		case <-told:
		case <-time.After(2 * time.Second):
			t.Fatalf("the restart for %s was not told", exe)
		}
	}
	restart("/new/ouro")
	restart("/other/ouro")
	// The event is not part of the transcript; the answer after it is, so
	// that the stream clearly passed both restart events.
	live <- plugin.SessionEvent{Kind: plugin.SessionAnswer, Text: "done"}
	collect(t, batches, 1)
	if s.watches[0].Err() != nil {
		t.Fatal("the restart ended the watch")
	}
}

// A restart nobody listens to changes nothing: the window stays and goes on
// showing the thread.
func TestRestartWithoutAPageStays(t *testing.T) {
	live := make(chan plugin.SessionEvent, 1)
	s := &fakeSessions{live: live}
	w := testWindow(t, s)
	batches := make(chan []Event, 2)
	w.onEmit(func(events []Event) { batches <- events })
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	live <- plugin.SessionEvent{Kind: plugin.SessionRestart, Text: "/new/ouro"}
	live <- plugin.SessionEvent{Kind: plugin.SessionAnswer, Text: "done"}
	collect(t, batches, 1)
	if s.watches[0].Err() != nil {
		t.Fatal("the restart ended the watch")
	}
}

// A node that started anew from another build, as a rebuild in another
// session makes it do, is told to the page even if no restart event of the
// thread says so; the window stays, and the next Open shows the new node.
func TestOpenNoticesANewNodeImage(t *testing.T) {
	tells := &tellingSessions{fakeSessions: &fakeSessions{}}
	tells.instance = func(context.Context) (plugin.NodeInstance, error) {
		return plugin.NodeInstance{ID: "aaa"}, nil
	}
	w := testWindow(t, tells)
	told := make(chan struct{}, 2)
	w.onRestart(func() { told <- struct{}{} })
	if _, err := w.Open(); err != nil { // the first image is only remembered
		t.Fatal(err)
	}
	if _, err := w.Open(); err != nil { // and the same one tells nothing
		t.Fatal(err)
	}
	select {
	case <-told:
		t.Fatal("told of the same build")
	default:
	}
	tells.instance = func(context.Context) (plugin.NodeInstance, error) {
		return plugin.NodeInstance{ID: "bbb", Executable: "/new/ouro"}, nil
	}
	// The node that answers Open is the one that runs anew: what it tells is
	// the fresh snapshot the page shows, and the watch is the one on it.
	tells.past = []plugin.SessionEvent{{Kind: plugin.SessionMessage, Text: "again"}, {Kind: plugin.SessionAnswer, Text: "new"}}
	snapshot, err := w.Open()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-told:
	case <-time.After(2 * time.Second):
		t.Fatal("the new build was not told")
	}
	if len(snapshot.Events) != 2 || snapshot.Events[1].Text != "new" {
		t.Fatalf("the snapshot of the new node: %+v", snapshot.Events)
	}
	if len(tells.watches) != 3 || tells.watches[2].Err() != nil {
		t.Fatalf("the watch of the new node: %d watches", len(tells.watches))
	}
}

// A node whose image cannot be read, or that tells none, changes nothing; nor
// does a service that cannot tell.
func TestNoticeRestartKeepsTheWindow(t *testing.T) {
	for name, instance := range map[string]func(context.Context) (plugin.NodeInstance, error){
		"error": func(context.Context) (plugin.NodeInstance, error) {
			return plugin.NodeInstance{}, errors.New("no answer")
		},
		"no id": func(context.Context) (plugin.NodeInstance, error) {
			return plugin.NodeInstance{Executable: "/new/ouro"}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			tells := &tellingSessions{fakeSessions: &fakeSessions{}}
			tells.instance = func(context.Context) (plugin.NodeInstance, error) {
				return plugin.NodeInstance{ID: "aaa"}, nil
			}
			w := testWindow(t, tells)
			told := 0
			w.onRestart(func() { told++ })
			if _, err := w.Open(); err != nil {
				t.Fatal(err)
			}
			tells.instance = instance
			if _, err := w.Open(); err != nil {
				t.Fatal(err)
			}
			if told != 0 {
				t.Fatalf("told of a restart %d times", told)
			}
		})
	}
	// A service that cannot tell at all.
	w := testWindow(t, &fakeSessions{})
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
}

// Send gives the thread the text through Steer, and the message says the
// window sent it: the node starts the answer with it, hands it to the one on
// its way, or takes it as the answer to the question the thread asks. Send
// never asks, which would queue the answer to a question behind it.
func TestSendSteers(t *testing.T) {
	s := &fakeSessions{}
	w := testWindow(t, s)
	if err := w.Send("  hello  "); err != nil {
		t.Fatal(err)
	}
	if len(s.steers) != 1 || s.steers[0] != (sent{plugin.ThreadID, "hello", "gui"}) {
		t.Fatalf("steers: %+v", s.steers)
	}
	if s.opens != 1 {
		t.Fatalf("the node was opened %d times", s.opens)
	}
	s.steerErr = errors.New("provider gone")
	if err := w.Send("next"); !errors.Is(err, s.steerErr) || len(s.steers) != 2 {
		t.Fatalf("a failed send: %v, %+v", err, s.steers)
	}
	if err := w.Send(" \n\t "); err == nil || len(s.steers) != 2 {
		t.Fatalf("an empty message was sent: %v", err)
	}
	if len(s.asks) != 0 {
		t.Fatalf("the window asked: %+v", s.asks)
	}
	if s.opens != 1 {
		t.Fatalf("the node was opened again: %d", s.opens)
	}
}

func TestSendFailsWithoutANode(t *testing.T) {
	s := &fakeSessions{openErr: errors.New("not set up")}
	w := testWindow(t, s)
	if err := w.Send("hello"); err == nil || len(s.steers) != 0 {
		t.Fatalf("send: %v, steers %+v", err, s.steers)
	}
	w2 := testWindow(t, s)
	w2.cancel()
	if err := w2.Send("hello"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a closed window sent: %v", err)
	}
}

// Stop cancels the thread itself: the node also stops the answers the thread
// handed to other sessions.
func TestStopCancelsTheThread(t *testing.T) {
	s := &fakeSessions{}
	w := testWindow(t, s)
	if err := w.Stop(); err != nil {
		t.Fatal(err)
	}
	if len(s.canceled) != 1 || s.canceled[0] != plugin.ThreadID {
		t.Fatalf("canceled: %v", s.canceled)
	}
	s.cancelErr = errors.New("nothing to stop")
	if err := w.Stop(); err == nil {
		t.Fatal("a failed cancel was hidden")
	}
}

// The window releases the node it started, once, and leaves a node it found
// running alone.
func TestCloseReleasesTheNodeItStarted(t *testing.T) {
	s := &fakeSessions{started: true, live: make(chan plugin.SessionEvent)}
	w := testWindow(t, s)
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	watch := s.watches[0]
	w.Close()
	canceled(t, watch)
	if s.releases != 1 {
		t.Fatalf("released %d times", s.releases)
	}
	w.Close()
	if s.releases != 1 {
		t.Fatalf("released again: %d", s.releases)
	}

	other := &fakeSessions{}
	found := testWindow(t, other)
	if _, err := found.Open(); err != nil {
		t.Fatal(err)
	}
	found.Close()
	if other.releases != 0 {
		t.Fatalf("released a node it did not start: %d", other.releases)
	}
}

func TestOpenFails(t *testing.T) {
	s := &fakeSessions{openErr: errors.New("not set up")}
	if _, err := testWindow(t, s).Open(); err == nil {
		t.Fatal("opened without a node")
	}
	s = &fakeSessions{watchErr: errors.New("gone")}
	if _, err := testWindow(t, s).Open(); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("watch: %v", err)
	}
}

// A call of a tool shows what the plugin of the tool wants shown, and how it
// ended; a question shows what to choose from until it is answered.
func TestEventText(t *testing.T) {
	w := newWindow(&profile{}, "")
	if got := w.event(plugin.SessionEvent{Kind: plugin.SessionStep, Tool: "bash", Args: json.RawMessage(`"go test"`)}); got.Text != "bash" {
		t.Fatalf("a call without a view: %+v", got)
	}
	if got := w.event(plugin.SessionEvent{Kind: plugin.SessionStep, Tool: "bash", Done: true, Err: "exit 1"}); !got.Failed || got.Text != "bash" {
		t.Fatalf("a failed call: %+v", got)
	}

	k := kernel.New()
	if err := k.Start(plugin.New("view", func(ctx *plugin.Context, _ struct{}) error {
		plugin.Add(ctx, plugin.ToolView{
			Tool:   "bash",
			Show:   func(args json.RawMessage) string { return "bash · " + string(args) },
			Detail: func(plugin.Step) string { return "· ok" },
		})
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	shown := newWindow(&profile{ctx: k.Context()}, "")
	call := plugin.SessionEvent{Kind: plugin.SessionStep, Tool: "bash", Args: json.RawMessage(`"go test"`)}
	if got := shown.event(call); got.Text != `bash · "go test"` {
		t.Fatalf("a call with a view: %+v", got)
	}
	call.Done = true
	if got := shown.event(call); got.Text != `bash · "go test" · ok` {
		t.Fatalf("an ended call with a view: %+v", got)
	}

	asked := w.event(plugin.SessionEvent{Kind: plugin.SessionAsked, Args: json.RawMessage(`{"question":"Which?","options":["a","b"],"recommended":"b"}`)})
	if asked.Text != "Which?" || len(asked.Options) != 2 || asked.Recommended != "b" {
		t.Fatalf("question: %+v", asked)
	}
	answered := w.event(plugin.SessionEvent{Kind: plugin.SessionAsked, Done: true, Text: "a"})
	if answered.Text != "a" || answered.Options != nil {
		t.Fatalf("answered question: %+v", answered)
	}
	other := w.event(plugin.SessionEvent{Kind: plugin.SessionAnswer, Text: "done", At: time.Unix(1, 0)})
	if other.Kind != plugin.SessionAnswer || other.Text != "done" {
		t.Fatalf("answer: %+v", other)
	}
}

// A watch that another open replaced passes nothing on and tells no end: the
// page shows the new one.
func TestStaleWatchTellsNothing(t *testing.T) {
	live := make(chan plugin.SessionEvent, 1)
	s := &fakeSessions{live: live}
	w := testWindow(t, s)
	emitted := 0
	ended := 0
	w.onEmit(func([]Event) { emitted++ })
	w.onEnded(func() { ended++ })
	if _, err := w.Open(); err != nil {
		t.Fatal(err)
	}
	// As if another open had replaced the watch before its batch went out.
	w.mu.Lock()
	w.gen++
	w.mu.Unlock()
	live <- plugin.SessionEvent{Kind: plugin.SessionAnswer, Text: "gone"}
	time.Sleep(20 * time.Millisecond)
	w.end(0) // for a watch that is not the current one
	if emitted != 0 || ended != 0 {
		t.Fatalf("told %d batches and %d ends of a stale watch", emitted, ended)
	}
}

type cancelingWatchSessions struct {
	*fakeSessions
	onWatch func()
}

func (s *cancelingWatchSessions) Watch(ctx context.Context, id string) ([]plugin.SessionEvent, <-chan plugin.SessionEvent, error) {
	if s.onWatch != nil {
		s.onWatch()
	}
	return s.fakeSessions.Watch(ctx, id)
}

func TestWindowAssetsCancelDuringOpenAnsweredQuestionAndDefaultSource(t *testing.T) {
	s := &fakeSessions{}
	w := testWindow(t, s)
	if got := w.Assets(); got == "" || got != assetVersion() {
		t.Fatalf("Assets() = %q, want %q", got, assetVersion())
	}

	// Empty source falls back to "gui" in Send.
	w.source = ""
	if err := w.Send("hello"); err != nil {
		t.Fatal(err)
	}
	if len(s.steers) != 1 || s.steers[0].source != "gui" {
		t.Fatalf("steers = %+v, want source gui", s.steers)
	}

	// An answered question before the cutoff clears the open-question prelude slot.
	t0 := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	sAnswered := &fakeSessions{past: []plugin.SessionEvent{
		{Kind: plugin.SessionAsked, Args: json.RawMessage(`{"question":"Old?","options":["a","b"]}`), At: t0},
		{Kind: plugin.SessionAsked, Done: true, Text: "a", At: t0.Add(time.Minute)},
		{Kind: plugin.SessionMessage, Text: "recent", At: t0.Add(10 * time.Hour)},
		{Kind: plugin.SessionAnswer, Text: "done", At: t0.Add(11 * time.Hour)},
	}}
	wAnswered := testWindow(t, sAnswered)
	snap, err := wAnswered.Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range snap.Events {
		if ev.Kind == plugin.SessionAsked {
			t.Fatalf("answered old question leaked into initial prelude: %+v", snap.Events)
		}
	}

	// Closing/canceling the window while Watch succeeds causes Open to abort with ctx.Err().
	cw := &cancelingWatchSessions{fakeSessions: &fakeSessions{live: make(chan plugin.SessionEvent)}}
	wCancel := testWindow(t, cw)
	cw.onWatch = func() { wCancel.cancel() }
	if _, err := wCancel.Open(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open after cancel during Watch = %v, want context.Canceled", err)
	}
}
