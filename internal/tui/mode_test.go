package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// The dialog of the modes shows off and yolo with click targets matching each
// option's rendered width.
func TestModeDialogChoices(t *testing.T) {
	m, _ := newModel(t)
	m.screen = screenMode
	for at := range modeNames {
		m.mode.at = at
		view, hits := m.mode.view(m)
		plain := ansi.Strip(view)
		if !strings.Contains(plain, modeNames[at]) {
			t.Errorf("%s: missing from dialog:\n%s", modeNames[at], plain)
		}
		if want := len(modeNames[at]) + 2; hits[at].to-hits[at].from != want {
			t.Errorf("%s: the click is %d cells wide, want %d", modeNames[at], hits[at].to-hits[at].from, want)
		}
	}
}
