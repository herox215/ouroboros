package assistant

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"ouroboros/internal/agent"
	"ouroboros/internal/config"
)

// fileTools are the tools for files, which the files plugin contributes: the
// prompt of the owner's agent says how to use them.
var fileTools = []string{"read", "write", "edit", "list", "delete", toolSearch}

// toolSearch is the tool for files the prompt points to for finding text.
const toolSearch = "search"

// ToolBash is the tool that runs a command of the shell, which the shell
// plugin contributes.
const ToolBash = "bash"

// pick returns the tools the entries of allowed name, which is a list from the
// configuration: config.AllTools stands for every tool, and an entry with
// settings configures its tool. What is not a tool, a tool that is listed
// twice and settings a tool does not take are errors, so that a typo neither
// takes a tool away nor leaves one wider open than the owner meant.
func pick(all []agent.Tool, allowed []config.Entry) ([]agent.Tool, error) {
	every := false
	entries := map[string]config.Entry{}
	for _, e := range allowed {
		if _, twice := entries[e.Tool]; twice {
			return nil, fmt.Errorf("the tool %q is listed twice", e.Tool)
		}
		entries[e.Tool] = e
		if e.Tool == config.AllTools {
			if e.Settings != nil {
				return nil, fmt.Errorf("%q stands for every tool and takes no settings: list the tool they are for", config.AllTools)
			}
			every = true
			continue
		}
		at := slices.IndexFunc(all, func(t agent.Tool) bool { return t.Name == e.Tool })
		if at < 0 {
			known := make([]string, len(all))
			for i, t := range all {
				known[i] = t.Name
			}
			return nil, fmt.Errorf("unknown tool %q (there are: %s)", e.Tool, strings.Join(known, ", "))
		}
	}
	var picked []agent.Tool
	for _, t := range all {
		e, listed := entries[t.Name]
		if !listed && !every {
			continue
		}
		t, err := configure(t, e.Settings)
		if err != nil {
			return nil, err
		}
		picked = append(picked, t)
	}
	return picked, nil
}

// configure returns t as it runs with the settings of its entry in the
// configuration, nil for a tool that is listed without any.
func configure(t agent.Tool, settings json.RawMessage) (agent.Tool, error) {
	if t.Configure == nil {
		if len(settings) > 0 && string(settings) != "{}" {
			return t, fmt.Errorf("the tool %s takes no settings", t.Name)
		}
		return t, nil
	}
	if settings == nil {
		settings = json.RawMessage("{}")
	}
	return t.Configure(settings)
}

// HowItEnded is what a front end shows of a tool call once it ended, after
// the line of the tool: how long it took, or why it failed. It is for the
// Detail of a plugin.ToolView.
func HowItEnded(s Step) string {
	if !s.Done {
		return ""
	}
	if s.Err != nil {
		return "✗ " + oneLine.Replace(firstLine(s.Err.Error()))
	}
	ended := "✓ " + s.Took.Round(time.Millisecond).String()
	// A remark is not cut: the front end that shows it shortens its paths.
	if line, _, _ := strings.Cut(s.Remark, "\n"); line != "" {
		ended += " · " + oneLine.Replace(line)
	}
	return ended
}

// firstLine is the first line of a text, at most 120 bytes of it where a
// character begins: what a front end has room for next to the line of a tool
// call.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) <= 120 {
		return s
	}
	cut := 120
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
