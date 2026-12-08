package tui

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"ouroboros/plugin"
)

type changesBackend struct {
	*fakeBackend
	changes []string
	err     error
}

func (b *changesBackend) Changes() ([]string, error) {
	return b.changes, b.err
}

// TestModeCommandsDialogAndClicks covers /yolo and /cyberpsycho argument
// validation, toggling cyberpsycho on and off, opening /mode, navigating and
// clicking choices in the mode dialog, and cyberpsycho title glitch frames.
func TestModeCommandsDialogAndClicks(t *testing.T) {
	m, b := newModel(t)

	if cmd := run(m, "/yolo extra"); cmd != nil || !m.noticeErr || m.notice != "/yolo takes no arguments" {
		t.Fatalf("yolo args: cmd %v, notice %q (err=%v)", cmd, m.notice, m.noticeErr)
	}

	deliver(m, run(m, "/cyberpsycho"))
	if !slices.Equal(b.modes, []string{"cyberpsycho"}) {
		t.Fatalf("modes after on: %v", b.modes)
	}
	b.status.Cyberpsycho = true
	m.Update(m.refreshStatus())

	deliver(m, run(m, "/cyberpsycho"))
	if !slices.Equal(b.modes, []string{"cyberpsycho", "off"}) || m.notice != "cyberpsycho mode off" {
		t.Fatalf("modes after off: %v, notice %q", b.modes, m.notice)
	}

	b.status.Cyberpsycho = true
	m.Update(m.refreshStatus())
	run(m, "/mode ")
	if m.screen != screenMode || m.mode.at != 2 {
		t.Fatalf("screen %v, at %d", m.screen, m.mode.at)
	}
	if hint := ansi.Strip(m.footerHint()); !strings.Contains(hint, "←→ choose · enter set · esc back") {
		t.Fatalf("footerHint: %q", hint)
	}
	for _, tick := range []int{1, 3} {
		m.ticks = tick
		v, _ := m.mode.view(m)
		plain := ansi.Strip(v)
		if !strings.Contains(plain, "DE") {
			t.Fatalf("tick %d lacks glitched title:\n%s", tick, plain)
		}
	}

	press(m, "left")
	if m.mode.at != 1 {
		t.Fatalf("after left: %d", m.mode.at)
	}
	press(m, "right")
	if m.mode.at != 2 {
		t.Fatalf("after right: %d", m.mode.at)
	}
	press(m, "z")
	if m.screen != screenMode || m.mode.at != 2 {
		t.Fatalf("unhandled key changed mode dialog: screen %v, at %d", m.screen, m.mode.at)
	}
	press(m, "esc")
	if m.screen != screenChat {
		t.Fatalf("after esc: %v", m.screen)
	}

	run(m, "/mode")
	dialog, hits := m.dialogView()
	left, top := m.dialogAt(dialog)
	cmd := m.clickDialog(left+2+hits[1].from, top+1+hits[1].line)
	deliver(m, cmd)
	if m.screen != screenChat || b.modes[len(b.modes)-1] != "yolo" {
		t.Fatalf("click mode: screen %v, modes %v", m.screen, b.modes)
	}
}

// TestShowChangesCommand covers /changes across front ends without Changes()
// and with errors, clean trees, short lists, and truncated lists.
func TestShowChangesCommand(t *testing.T) {
	m, b := newModel(t)
	deliver(m, run(m, "/changes"))
	if m.notice != "this front end cannot read the changes of the source" {
		t.Fatalf("without Changes(): %q", m.notice)
	}

	cb := &changesBackend{fakeBackend: b, err: errors.New("git status failed")}
	m.backend = cb
	deliver(m, run(m, "/changes"))
	if !m.noticeErr || m.notice != "git status failed" {
		t.Fatalf("error case: %q (err=%v)", m.notice, m.noticeErr)
	}

	cb.err = nil
	deliver(m, run(m, "/changes"))
	if m.notice != "the working tree is clean" {
		t.Fatalf("clean case: %q", m.notice)
	}

	cb.changes = []string{"M a.go", "M b.go"}
	deliver(m, run(m, "/changes"))
	if m.notice != "not committed: M a.go · M b.go" {
		t.Fatalf("two changes: %q", m.notice)
	}

	cb.changes = []string{"M a.go", "M b.go", "M c.go", "M d.go"}
	deliver(m, run(m, "/changes"))
	if m.notice != "not committed: M a.go · M b.go · M c.go · and 1 more" {
		t.Fatalf("four changes: %q", m.notice)
	}
}

// TestPeersDialogBranches covers loading, empty, and keyboard navigation states
// of the /peers dialog.
func TestPeersDialogBranches(t *testing.T) {
	m, _ := newModel(t)
	m.openPeers()
	if plain := ansi.Strip(m.View().Content); !strings.Contains(plain, "…") {
		t.Fatalf("unloaded peers view:\n%s", plain)
	}

	m.Update(peersListMsg{})
	if plain := ansi.Strip(m.View().Content); !strings.Contains(plain, "No peers are online.") {
		t.Fatalf("empty peers view:\n%s", plain)
	}
	if cmd := press(m, "enter"); cmd != nil || m.screen != screenPeers {
		t.Fatalf("enter on empty peers: cmd %v, screen %v", cmd, m.screen)
	}

	m.Update(peersListMsg{list: []PeerInfo{{ID: "p1", Name: "one"}, {ID: "p2", Name: "two"}}})
	press(m, "down")
	if m.peerList.sel != 1 {
		t.Fatalf("after down: %d", m.peerList.sel)
	}
	press(m, "up")
	if m.peerList.sel != 0 {
		t.Fatalf("after up: %d", m.peerList.sel)
	}
}

// TestQuestionWaitsForThreadMessage covers a question delegated back to a
// thread message, leaving no interactive prompt on the session itself.
func TestQuestionWaitsForThreadMessage(t *testing.T) {
	m, _ := newModel(t)
	m.apply(m.chat, Event{Kind: plugin.SessionAsked, Message: "msg-42", Text: "Deploy now?"}, false)
	if m.chat.asking != nil {
		t.Fatalf("expected nil asking, got %+v", m.chat.asking)
	}
	if len(m.chat.entries) == 0 || m.chat.entries[len(m.chat.entries)-1].text != "Waits for the thread to answer message msg-42: Deploy now?" {
		t.Fatalf("entries: %+v", m.chat.entries)
	}
}

// TestComposerDragAndPasteSelectionClear covers multi-step composer drag
// motion, releasing back on the origin spot, and clearing composer selection
// when a non-key textarea update mutates the input value.
func TestComposerDragAndPasteSelectionClear(t *testing.T) {
	_ = clipboardOf(t)
	m, _ := newModel(t)
	m.input.SetValue("hello world")
	m.layout()
	x, y := m.transcriptLeft()+promptWidth, m.composerTop()

	mouseAt(m, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	mouseAt(m, tea.MouseMotionMsg{X: x + 2, Y: y, Button: tea.MouseLeft})
	mouseAt(m, tea.MouseMotionMsg{X: x + 4, Y: y, Button: tea.MouseLeft})
	if m.inputSel == nil || m.inputSel.to.col != 4 {
		t.Fatalf("after second motion: %+v", m.inputSel)
	}
	mouseAt(m, tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft})
	if m.inputSel != nil {
		t.Fatalf("release at origin should clear selection: %+v", m.inputSel)
	}

	dragged(m, x, y, x+4, y)
	if m.inputSel == nil {
		t.Fatal("expected active selection after drag")
	}

	tmp := t.TempDir()
	pbpaste := filepath.Join(tmp, "pbpaste")
	if err := os.WriteFile(pbpaste, []byte("#!/bin/sh\nprintf pasted\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))
	m.Update(textarea.Paste())
	if m.inputSel != nil || !strings.Contains(m.input.Value(), "pasted") {
		t.Fatalf("after textarea.Paste(): sel %+v, val %q", m.inputSel, m.input.Value())
	}
}

// TestFrameShortComposerAndRunningRailClick covers mainView padding when the
// rendered composer has fewer rows than its height, and rendering/clicking
// running sessions in the right rail.
func TestFrameShortComposerAndRunningRailClick(t *testing.T) {
	m, _ := newModel(t)
	m.input.SetHeight(3)
	st := m.input.Styles()
	st.Focused.Base = st.Focused.Base.MaxHeight(1)
	st.Blurred.Base = st.Blurred.Base.MaxHeight(1)
	m.input.SetStyles(st)
	if got := strings.Split(m.mainView(), "\n"); len(got) != m.height {
		t.Fatalf("mainView lines: %d, want %d", len(got), m.height)
	}

	old := railShown
	railShown = func(*Model) bool { return true }
	t.Cleanup(func() { railShown = old })

	m2, _, fix := threadWithSessions(t, 170, 46)
	other := m2.conversation("e5f6-other")
	m2.apply(other, Event{Kind: plugin.SessionMessage, Text: "do else", At: m2.now()}, false)
	m2.apply(other, Event{Kind: plugin.SessionTitle, Text: "Other"}, false)
	m2.apply(other, Event{Kind: plugin.SessionStep, Tool: "read", Text: "read · a.go", At: m2.now()}, false)

	view := strip(m2.View().Content)
	if !strings.Contains(view, "RUNNING") || !strings.Contains(view, "OTHER") {
		t.Fatalf("rail with two running sessions:\n%s", view)
	}

	_, owners, top := m2.railLayout(max(1, m2.railWidth()-2*columnPad), m2.height)
	clicked := false
	for i, owner := range owners {
		if owner != nil {
			rx := m2.sideWidth() + m2.chatWidth() + 3
			mouseAt(m2, tea.MouseClickMsg{X: rx, Y: top + i, Button: tea.MouseLeft})
			if m2.chat != owner {
				t.Fatalf("rail click switched to %v, want %v", m2.chat, owner)
			}
			clicked = true
			break
		}
	}
	if !clicked {
		t.Fatal("no clickable owner row found in running rail")
	}

	m2.chat = m2.thread()
	m2.apply(fix, Event{Kind: plugin.SessionAnswer, Text: "done", At: m2.now()}, false)
	m2.apply(other, Event{Kind: plugin.SessionAnswer, Text: "done", At: m2.now()}, false)
	if rail := strip(m2.railView(m2.railWidth(), m2.height)); !strings.Contains(rail, "Nothing runs.") {
		t.Fatalf("empty running rail:\n%s", rail)
	}
}

// TestGatewayRefusalAndFieldHints covers long and blank gateway refusal reasons
// and field hints on non-secret schema fields.
func TestGatewayRefusalAndFieldHints(t *testing.T) {
	long := gatewaySaveError{err: plugin.GatewayRefusal{Reason: strings.Repeat("r", 170)}}.Error()
	if !strings.HasSuffix(long, "…") || !strings.HasPrefix(long, "Gateway not saved: ") {
		t.Fatalf("long refusal: %q", long)
	}
	blank := gatewaySaveError{err: plugin.GatewayRefusal{Reason: "  \n\t "}}.Error()
	if blank != "Gateway could not be saved; check the settings and try again" {
		t.Fatalf("blank refusal: %q", blank)
	}

	m, _ := openSettings(t, someSettings())
	m.config.gateways = []plugin.GatewaySettings{{
		Name:   "custom",
		Title:  "Custom",
		Fields: []plugin.GatewayField{{Key: "room", Kind: "text", Hint: "Matrix room identifier"}},
	}}
	m.config.gateway = "custom"
	rows := m.config.gatewayPage(m)
	var found bool
	for _, r := range rows {
		if r.label == "room" && r.note == "Matrix room identifier" {
			found = true
		}
	}
	if !found {
		t.Fatalf("hint not propagated in gatewayPage: %+v", rows)
	}
}

// TestSettingsWebSectionHostNameAndThreadOnlyTool covers the web GUI settings
// rows and edits, web password changes, lookupHostName fallbacks, and
// thread-only tool status labels.
func TestSettingsWebSectionHostNameAndThreadOnlyTool(t *testing.T) {
	if got := lookupHostName(func() (string, error) { return "", nil }); got != "localhost" {
		t.Fatalf("empty host: %q", got)
	}
	if got := lookupHostName(func() (string, error) { return "box", errors.New("offline") }); got != "localhost" {
		t.Fatalf("error host: %q", got)
	}
	if got := lookupHostName(func() (string, error) { return "mybox", nil }); got != "mybox" {
		t.Fatalf("valid host: %q", got)
	}

	s := someSettings()
	s.Tools[plugin.ForOwner].Tools = append(s.Tools[plugin.ForOwner].Tools, plugin.ToolState{
		Name: "command", Description: "Run a node command.", Allowed: true, ThreadOnly: true, OwnerOnly: true,
	})
	s.Web = plugin.WebSettings{Enabled: true, Port: 41340}
	m, _ := openSettings(t, s)
	pick(t, m, webSection, "Page of the thread", "")
	if got := shownValue(t, m, "Page of the thread"); got != "on, but served to nobody" {
		t.Fatalf("unconfigured web page value: %q", got)
	}
	pick(t, m, ownerSection, "command", "")
	if got := shownValue(t, m, "command"); got != "allowed, in the thread alone" {
		t.Fatalf("thread-only tool value: %q", got)
	}

	s.Web = plugin.WebSettings{Enabled: true, User: "alice", HasPassword: true, Port: 41340}
	m, b := openSettings(t, s)
	pick(t, m, webSection, "Page of the thread", "")
	if got := shownValue(t, m, "Page of the thread"); !strings.HasPrefix(got, "http://") || !strings.HasSuffix(got, ":41340/") {
		t.Fatalf("configured web page address: %q", got)
	}
	if got := shownValue(t, m, "Password"); got != "set, hidden" {
		t.Fatalf("password value: %q", got)
	}

	pick(t, m, webSection, "User", "change")
	press(m, "enter")
	m.config.input.SetValue("bob")
	do(m)
	if len(b.changes) == 0 || b.changes[len(b.changes)-1] != (Setting{Kind: plugin.SetWebUser, Value: "bob"}) {
		t.Fatalf("web user changes: %+v", b.changes)
	}

	pick(t, m, webSection, "Port", "change")
	press(m, "enter")
	m.config.input.SetValue("8080")
	do(m)
	if len(b.changes) == 0 || b.changes[len(b.changes)-1] != (Setting{Kind: plugin.SetWebPort, Value: "8080"}) {
		t.Fatalf("web port changes: %+v", b.changes)
	}

	pick(t, m, webSection, "Password", "change it")
	press(m, "enter")
	m.config.input.SetValue("s3cr3t")
	do(m)
	if b.webPassword != "s3cr3t" || !strings.Contains(m.notice, "the page asks for it from now on") {
		t.Fatalf("set web password: %q, notice %q", b.webPassword, m.notice)
	}

	pick(t, m, webSection, "Password", "change it")
	press(m, "enter")
	m.config.input.SetValue("")
	do(m)
	if b.webPassword != "" || !strings.Contains(m.notice, "is served to nobody") {
		t.Fatalf("clear web password: %q, notice %q", b.webPassword, m.notice)
	}
}

// TestViewCyberMarkHeaderAndHealthColor covers cyberpsycho header rendering,
// narrow cyberMark formatting, and healthColor before any health run.
func TestViewCyberMarkHeaderAndHealthColor(t *testing.T) {
	m, _ := newModel(t)
	m.status.Cyberpsycho = true
	m.width = 80
	head := ansi.Strip(m.headerView())
	if !strings.Contains(head, "CYBERPSYCHO MODE") {
		t.Fatalf("headerView lacks cyber mark: %q", head)
	}
	if mark := ansi.Strip(m.cyberMark()); strings.Contains(mark, "changes stay local") {
		t.Fatalf("narrow cyberMark should omit suffix: %q", mark)
	}
	m.status.Health = nil
	if got := m.healthColor(); got != muted {
		t.Fatalf("nil health color: %v, want %v", got, muted)
	}
}
