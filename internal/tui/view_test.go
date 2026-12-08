package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The history is as wide as its column leaves it, at most as wide as it
// reads well, and an answer is wrapped to it below its head, as the GUI
// writes it: every line of it begins with its text.
func TestAnswerIsWrappedToTheHistory(t *testing.T) {
	m, b := newModel(t)
	if w := m.history.Width(); w != 100-columnWidth(100)-2*columnPad {
		t.Fatalf("the history is %d wide in 100", w)
	}
	m.Update(tea.WindowSizeMsg{Width: 300, Height: 30})
	if w := m.history.Width(); w != transcriptMax {
		t.Fatalf("the history is %d wide in 300", w)
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	width := m.history.Width()
	b.reply = numbered(200)
	answered(t, m, say(t, m, "ping"))
	lines := strings.Split(ansi.Strip(m.history.GetContent()), "\n")
	for _, l := range lines[4:] {
		if !strings.HasPrefix(l, "w") || ansi.StringWidth(l) > width {
			t.Fatalf("a line of the answer %q in\n%s", l, strings.Join(lines, "\n"))
		}
	}
}

func TestRemovedCommandsAreAbsent(t *testing.T) {
	m, _ := newModel(t)
	for _, name := range []string{"pending", "approvals", "suggestions", "cyberpsycho", "changes"} {
		if len(m.matching("/"+name)) != 0 {
			t.Fatalf("/%s is offered", name)
		}
		run(m, "/"+name)
		if m.screen != screenChat || m.notice != "unknown command /"+name+": /help lists them" {
			t.Fatalf("/%s is still bound: %q", name, m.notice)
		}
	}
	run(m, "/help")
	if v := view(m); strings.Contains(v, "/pending") || strings.Contains(v, "/approvals") || strings.Contains(v, "/suggestions") || strings.Contains(v, "/cyberpsycho") || strings.Contains(v, "/changes") {
		t.Fatalf("obsolete help:\n%s", v)
	}
}

// In the debug mode the header is as wide as the screen, the mark on its
// right; a screen too narrow for more shows only the mark.
func TestDebugHeaderFillsTheLine(t *testing.T) {
	m, b := newModel(t)
	b.status.Debug = true
	m.Update(m.refreshStatus())
	debug := " DEBUG MODE "
	for _, width := range []int{40, 13, 12} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
		header := ansi.Strip(m.headerView())
		if lipgloss.Width(header) != width || !strings.HasSuffix(header, debug) {
			t.Fatalf("%d wide: %q", width, header)
		}
	}
	if header := ansi.Strip(m.headerView()); header != debug {
		t.Fatalf("only the mark: %q", header)
	}
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 30})
	if header := ansi.Strip(m.headerView()); !strings.Contains(header, "…") {
		t.Fatalf("the rest should be cut: %q", header)
	}
}

// A node that is not set up shows the logo above the hint when the chat has
// room for both, and the hint alone when not.
func TestLogoNeedsRoom(t *testing.T) {
	m, b := newModel(t)
	b.status = Status{}
	m.Update(m.refreshStatus())
	width, height := logoWidth()+4, len(logoLines)+11 // borders, header, input and footer
	logo := strings.TrimSpace(ansi.Strip(logoLines[len(logoLines)/2]))
	for _, size := range []struct {
		width, height int
		shown         bool
	}{{width, height, true}, {width - 1, height, false}, {width, height - 1, false}} {
		m.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
		v := view(m)
		if strings.Contains(v, logo) != size.shown || !strings.Contains(v, "Type /setup") {
			t.Fatalf("%d×%d, shown %v:\n%s", size.width, size.height, size.shown, v)
		}
	}
}

// In a low window the suggestions of a command take the rows of the
// conversation they need, and leave it one line: the screen stays as high
// as the window.
func TestSuggestionsInALowWindow(t *testing.T) {
	m, _ := newModel(t)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 16})
	m.input.SetValue("/")
	m.layout()
	if rows := strings.Count(m.View().Content, "\n") + 1; rows != 16 || m.chatHeight() != 1 || len(m.panelLines()) != min(maxSuggestions, m.panelHeight()) {
		t.Fatalf("%d rows:\n%s", rows, view(m))
	}
}

// The footer names the conversation on its left only once there is a word
// in it and something to say of it.
func TestChatTitleNeedsAConversation(t *testing.T) {
	m, _ := newModel(t)
	m.chat.context = 1200
	if got := m.chatTitle(); got != "" {
		t.Errorf("a chat without a word: %q", got)
	}
	fill(m, 1)
	if got := ansi.Strip(m.chatTitle()); !strings.HasPrefix(got, "context ") {
		t.Errorf("with a word: %q", got)
	}
	m.status.Configured = false
	if got := m.chatTitle(); got != "" {
		t.Errorf("a node that is not set up: %q", got)
	}
	m.status.Configured, m.chat.context = true, 0
	if got := m.chatTitle(); got != "" {
		t.Errorf("nothing known of the context: %q", got)
	}
}

// The footer is one line as wide as the window: the hint whole on the
// right, a cell before the edge, and the conversation in what it leaves.
func TestFooterFitsTheWindow(t *testing.T) {
	m, _ := newModel(t)
	fill(m, 1)
	m.chat.context, m.chat.pending = 1200, true
	title, hint := " "+ansi.Strip(m.chatTitle()), "esc stop "
	wide := lipgloss.Width(title)
	for _, width := range []int{100, len(hint) + wide + 1, len(hint) + wide, len(hint) + 3, len(hint) + 1, len(hint)} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
		got := ansi.Strip(m.footerView())
		if lipgloss.Width(got) != width || !strings.HasSuffix(got, hint) {
			t.Fatalf("at %d cells: %q", width, got)
		}
		left := strings.TrimRight(strings.TrimSuffix(got, hint), " ")
		switch room := width - len(hint) - 1; {
		case room >= wide:
			if left != title {
				t.Errorf("at %d cells the conversation is %q", width, left)
			}
		case room > 0:
			if lipgloss.Width(left) != room || !strings.HasSuffix(left, "…") {
				t.Errorf("at %d cells the conversation is cut to %q", width, left)
			}
		default:
			if left != "" {
				t.Errorf("at %d cells there is no room for %q", width, left)
			}
		}
	}
	// What there is to notice comes before the hint, apart from it; alone,
	// it stands alone.
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.setNotice("look", false)
	notice := lipgloss.NewStyle().Foreground(accent).Render("look")
	if got := m.footerHint(); got != notice+mutedStyle.Render("  │  ")+mutedStyle.Render("esc stop") {
		t.Errorf("a notice with a hint: %q", got)
	}
	m.chat.pending = false
	if got := m.footerHint(); got != notice+mutedStyle.Render("") {
		t.Errorf("a notice alone: %q", got)
	}
}

// A rune is wide where the terminal gives it two cells: in the blocks of
// Chinese, Japanese and Korean, and only there, up to the edges of each.
func TestWideRune(t *testing.T) {
	for _, r := range []rune{'a', 0x10ff, 0x1160, 0x2e7f, 0xa4d0, 0xabff, 0xd7a4, 0xf8ff, 0xfb00, 0xfe2f, 0xfe70, 0xfeff, 0xff61, 0xffdf, 0xffe7, 0x1ffff} {
		if wideRune(r) {
			t.Errorf("%U is wide", r)
		}
	}
	for _, r := range []rune{0x1100, 0x115f, 0x2e80, 0xa4cf, 0xac00, 0xd7a3, 0xf900, 0xfaff, 0xfe30, 0xfe6f, 0xff00, 0xff60, 0xffe0, 0xffe6, 0x20000, '两'} {
		if !wideRune(r) {
			t.Errorf("%U is not wide", r)
		}
	}
}

// The newest word comes in as noise and settles letter by letter, each
// letter with glyphs of its own from frame to frame; what is no letter or
// digit stands from the first.
func TestThreadInSettlesLetterByLetter(t *testing.T) {
	for frame, want := range []string{"at ╲:┼╪▖▗", "at 3:2▌▐░", "at 3:2│┼m", "at 3:23pm"} {
		if got := threadIn("at 3:23pm", frame); got != want {
			t.Errorf("frame %d: %q, want %q", frame, got, want)
		}
	}
}

// The requests list what waits: Accept all and the head of the suggested
// changes only when there is something for them, and each suggestion with
// The line below the composer says how to stop an answer on its way; with
// the list of the jobs it says how to hide it, after what else it says.
func TestFooterHints(t *testing.T) {
	m, _ := newModel(t)
	if got := ansi.Strip(m.footerHint()); got != "" {
		t.Errorf("idle: %q", got)
	}
	m.chat.pending = true
	if got := ansi.Strip(m.footerHint()); got != "esc stop" {
		t.Errorf("an answer on its way: %q", got)
	}
	m.jobsShown = true
	if got := ansi.Strip(m.footerHint()); got != "esc stop · "+jobsKey+" hide" {
		t.Errorf("with the jobs: %q", got)
	}
	m.chat.pending = false
	if got := ansi.Strip(m.footerHint()); got != jobsKey+" hide" {
		t.Errorf("with the jobs alone: %q", got)
	}
}

// Header and footer leave the rest of the window to the body.
func TestBodyHeight(t *testing.T) {
	m, _ := newModel(t)
	if got := m.bodyHeight(); got != m.height-2 {
		t.Fatalf("the body of %d rows of %d", got, m.height)
	}
}

// A window that changes size keeps a history scrolled up where it was: only
// a history that follows its end comes to it anew.
func TestResizingKeepsAScrolledHistoryInPlace(t *testing.T) {
	m, _ := newModel(t)
	fill(m, 80)
	scroll(t, m, press(m, "pgup"))
	at := m.history.YOffset()
	if m.history.AtBottom() {
		t.Fatal("the history should be scrolled up")
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if got := m.history.YOffset(); got != at || m.history.AtBottom() {
		t.Fatalf("the history went from %d to %d", at, got)
	}
}

// What the owner writes stands to the right: the head of its message above
// its words, all of them at one inset, the block ending at the right edge of
// the chat. What the agent answers stays at the left.
func TestMessageOfTheOwnerStandsToTheRight(t *testing.T) {
	m, _ := newModel(t)
	answered(t, m, say(t, m, "ping"))
	lines := strings.Split(ansi.Strip(m.history.GetContent()), "\n")
	width := m.history.Width()
	head, words, answer := lines[0], lines[1], lines[3]
	at := len(head) - len(strings.TrimLeft(head, " "))
	if at <= width/2 || lipgloss.Width(head) != width {
		t.Fatalf("the head of the message stands at %d of %d, not at the right: %q", at, width, head)
	}
	if got := len(words) - len(strings.TrimLeft(words, " ")); got != at || !strings.HasSuffix(words, "ping") {
		t.Fatalf("the words of the owner stand at %d, its head at %d: %q", got, at, words)
	}
	if !strings.HasPrefix(answer, "alpha · ") {
		t.Fatalf("the answer of the agent does not stand at the left: %q", answer)
	}
	// A long message is wrapped narrower than the chat, its lines at that
	// one inset as well, so that what the owner writes stays to the right.
	long := strings.Split(ansi.Strip(mineBlock("You · 12:00", strings.Repeat("word ", 60), width)), "\n")
	inset, widest := -1, 0
	for _, l := range long {
		left := len(l) - len(strings.TrimLeft(l, " "))
		if inset < 0 {
			inset = left
		}
		if left != inset || lipgloss.Width(strings.TrimLeft(l, " ")) > bubbleWidth(width) {
			t.Fatalf("the lines of a long message stand at %d, not at %d: %q", left, inset, l)
		}
		widest = max(widest, lipgloss.Width(l))
	}
	if widest != width {
		t.Fatalf("the message ends at %d, not at the right edge %d", widest, width)
	}
}
