package markdown

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ouroboros/internal/board"
)

type ticketDoc struct {
	item      board.Item
	branch    string
	reviewURL string
	path      string
}

func parseTicket(boardID, laneID, path string, raw []byte, modTime time.Time) ticketDoc {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	meta, rest := splitFrontmatter(text)
	body, commentsSection := splitCommentsSection(rest)
	comments := parseComments(commentsSection, modTime.UTC())

	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	id := strings.TrimSpace(meta.id)
	if id == "" {
		id = deriveIDFromStem(stem)
	}
	title := strings.TrimSpace(meta.title)
	if title == "" {
		title = deriveTitle(body, stem)
	}
	created := meta.created
	if created.IsZero() {
		created = modTime.UTC()
	}
	updated := meta.updated
	if updated.IsZero() {
		updated = created
	}

	item := board.Item{
		ID:       id,
		Key:      fmt.Sprintf("%s#%s", boardID, id),
		BoardID:  boardID,
		Title:    title,
		Body:     strings.TrimSpace(body),
		LaneID:   laneID,
		URL:      meta.reviewURL,
		Author:   meta.author,
		Labels:   meta.labels,
		Created:  created,
		Updated:  updated,
		Comments: comments,
	}
	if meta.reviewURL != "" {
		item.Reviews = []board.LinkedReview{{
			ID:         meta.reviewURL,
			Title:      title,
			State:      board.ReviewOpen,
			HeadBranch: meta.branch,
			URL:        meta.reviewURL,
			Updated:    updated,
		}}
	}

	return ticketDoc{
		item:      item,
		branch:    meta.branch,
		reviewURL: meta.reviewURL,
		path:      path,
	}
}

func renderTicket(doc ticketDoc) []byte {
	var b strings.Builder
	b.WriteString("---\n")
	writeYAMLField(&b, "id", doc.item.ID)
	writeYAMLField(&b, "title", doc.item.Title)
	if !doc.item.Created.IsZero() {
		writeYAMLField(&b, "created", doc.item.Created.UTC().Format(time.RFC3339))
	}
	if !doc.item.Updated.IsZero() {
		writeYAMLField(&b, "updated", doc.item.Updated.UTC().Format(time.RFC3339))
	}
	if doc.item.Author != "" {
		writeYAMLField(&b, "author", doc.item.Author)
	}
	if len(doc.item.Labels) > 0 {
		quoted := make([]string, len(doc.item.Labels))
		for i, lbl := range doc.item.Labels {
			quoted[i] = yamlScalar(lbl)
		}
		b.WriteString("labels: [")
		b.WriteString(strings.Join(quoted, ", "))
		b.WriteString("]\n")
	}
	if doc.branch != "" {
		writeYAMLField(&b, "branch", doc.branch)
	}
	if doc.reviewURL != "" {
		writeYAMLField(&b, "review_url", doc.reviewURL)
	}
	b.WriteString("---\n")

	if body := strings.TrimSpace(doc.item.Body); body != "" {
		b.WriteByte('\n')
		b.WriteString(body)
		b.WriteByte('\n')
	}

	if len(doc.item.Comments) > 0 {
		b.WriteString("\n## Comments\n")
		for _, c := range doc.item.Comments {
			b.WriteByte('\n')
			b.WriteString(formatCommentHeading(c))
			b.WriteString("\n\n")
			b.WriteString(strings.TrimSpace(c.Body))
			b.WriteByte('\n')
		}
	}
	return []byte(b.String())
}

func formatCommentHeading(c board.ItemComment) string {
	var parts []string
	if c.Author != "" {
		parts = append(parts, "@"+c.Author)
	}
	if !c.Created.IsZero() {
		parts = append(parts, c.Created.UTC().Format(time.RFC3339))
	}
	head := "### " + strings.Join(parts, " · ")
	if c.ID != "" {
		head += " [id:" + c.ID + "]"
	}
	return head
}

type frontmatter struct {
	id        string
	title     string
	created   time.Time
	updated   time.Time
	author    string
	labels    []string
	branch    string
	reviewURL string
}

func splitFrontmatter(text string) (frontmatter, string) {
	if !strings.HasPrefix(text, "---\n") {
		return frontmatter{}, text
	}
	rest := text[len("---\n"):]
	lines := strings.Split(rest, "\n")
	endIdx := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return frontmatter{}, text
	}
	fm := parseFrontmatterLines(lines[:endIdx])
	body := strings.Join(lines[endIdx+1:], "\n")
	return fm, body
}

func parseFrontmatterLines(lines []string) frontmatter {
	var fm frontmatter
	inLabels := false
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if inLabels && strings.HasPrefix(trimmed, "- ") {
			if val := unquoteYAML(strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))); val != "" {
				fm.labels = append(fm.labels, val)
			}
			continue
		}
		inLabels = false
		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)
		switch key {
		case "id":
			fm.id = unquoteYAML(val)
		case "title":
			fm.title = unquoteYAML(val)
		case "created":
			if t, err := time.Parse(time.RFC3339, unquoteYAML(val)); err == nil {
				fm.created = t.UTC()
			}
		case "updated":
			if t, err := time.Parse(time.RFC3339, unquoteYAML(val)); err == nil {
				fm.updated = t.UTC()
			}
		case "author":
			fm.author = unquoteYAML(val)
		case "branch":
			fm.branch = unquoteYAML(val)
		case "review_url":
			fm.reviewURL = unquoteYAML(val)
		case "labels":
			if val == "" {
				inLabels = true
			} else {
				fm.labels = parseInlineList(val)
			}
		}
	}
	return fm
}

func parseInlineList(val string) []string {
	val = strings.TrimSpace(val)
	val = strings.TrimPrefix(val, "[")
	val = strings.TrimSuffix(val, "]")
	if strings.TrimSpace(val) == "" {
		return nil
	}
	parts := strings.Split(val, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := unquoteYAML(strings.TrimSpace(p)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func splitCommentsSection(text string) (string, string) {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "## Comments" {
			return strings.Join(lines[:i], "\n"), strings.Join(lines[i+1:], "\n")
		}
	}
	return text, ""
}

func parseComments(section string, fallbackTime time.Time) []board.ItemComment {
	if strings.TrimSpace(section) == "" {
		return nil
	}
	lines := strings.Split(section, "\n")
	var comments []board.ItemComment
	var curHead string
	var curLines []string

	flush := func() {
		if curHead == "" {
			return
		}
		body := strings.TrimSpace(strings.Join(curLines, "\n"))
		comments = append(comments, buildComment(curHead, body, fallbackTime))
		curHead = ""
		curLines = nil
	}

	for _, line := range lines {
		if head, ok := strings.CutPrefix(line, "### "); ok {
			flush()
			curHead = strings.TrimSpace(head)
			continue
		}
		if curHead != "" {
			curLines = append(curLines, line)
		}
	}
	flush()
	return comments
}

func buildComment(heading, body string, fallbackTime time.Time) board.ItemComment {
	var id, author string
	var created time.Time

	rest := heading
	if start := strings.LastIndex(rest, "[id:"); start >= 0 && strings.HasSuffix(rest, "]") {
		id = strings.TrimSpace(rest[start+len("[id:") : len(rest)-1])
		rest = strings.TrimSpace(rest[:start])
	}

	for _, part := range strings.Split(rest, "·") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "@") {
			author = strings.TrimPrefix(p, "@")
			continue
		}
		if t, err := time.Parse(time.RFC3339, p); err == nil {
			created = t.UTC()
		}
	}

	if created.IsZero() {
		created = fallbackTime
	}
	if id == "" {
		sum := sha256.Sum256([]byte(heading + "\n" + body))
		id = "c-" + hex.EncodeToString(sum[:6])
	}

	return board.ItemComment{
		ID:      id,
		Author:  author,
		Body:    body,
		Created: created,
		Updated: created,
	}
}

func deriveIDFromStem(stem string) string {
	if prefix, _, ok := strings.Cut(stem, "-"); ok {
		if _, err := strconv.Atoi(prefix); err == nil {
			return prefix
		}
	}
	return stem
}

func deriveTitle(body, stem string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if h, ok := strings.CutPrefix(trimmed, "# "); ok {
			if t := strings.TrimSpace(h); t != "" {
				return t
			}
		}
	}
	return humanizeID(stem)
}

func humanizeID(id string) string {
	parts := strings.FieldsFunc(id, func(r rune) bool {
		return r == '-' || r == '_'
	})
	for i, p := range parts {
		runes := []rune(p)
		runes[0] = unicode.ToUpper(runes[0])
		parts[i] = string(runes)
	}
	return strings.Join(parts, " ")
}

func slugify(title string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case !prevDash && b.Len() > 0:
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "item"
	}
	return out
}

func writeYAMLField(b *strings.Builder, key, val string) {
	b.WriteString(key)
	b.WriteString(": ")
	b.WriteString(yamlScalar(val))
	b.WriteByte('\n')
}

func yamlScalar(val string) string {
	if needsYAMLQuote(val) {
		return strconv.Quote(val)
	}
	return val
}

func needsYAMLQuote(val string) bool {
	if val == "" || strings.TrimSpace(val) != val {
		return true
	}
	return strings.ContainsAny(val, ":#\"'[]{},")
}

func unquoteYAML(val string) string {
	if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
		if s, err := strconv.Unquote(val); err == nil {
			return s
		}
	}
	if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
		return val[1 : len(val)-1]
	}
	return val
}

func isDefaultTerminal(laneID string) bool {
	switch strings.ToLower(laneID) {
	case "done", "closed", "archive":
		return true
	}
	return false
}

func validLaneName(laneID string) bool {
	if laneID == "" || laneID == "." || laneID == ".." || strings.HasPrefix(laneID, ".") {
		return false
	}
	return !strings.ContainsAny(laneID, `/\`)
}

func nextNumericID(docs []ticketDoc) int {
	next := 1
	for _, d := range docs {
		if n, err := strconv.Atoi(d.item.ID); err == nil && n >= next {
			next = n + 1
		}
	}
	return next
}

func nextCommentID(comments []board.ItemComment) string {
	next := 1
	for _, c := range comments {
		if rest, ok := strings.CutPrefix(c.ID, "c-"); ok {
			if n, err := strconv.Atoi(rest); err == nil && n >= next {
				next = n + 1
			}
		}
	}
	return fmt.Sprintf("c-%d", next)
}

func parseBoardYAML(raw []byte) []board.Lane {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var lanes []board.Lane
	seen := make(map[string]struct{})
	inLanes := false
	curIdx := -1
	explicitTerminal := false

	finalizeCurrent := func() {
		if curIdx < 0 {
			return
		}
		if lanes[curIdx].Name == "" {
			lanes[curIdx].Name = humanizeID(lanes[curIdx].ID)
		}
		if !explicitTerminal {
			lanes[curIdx].Terminal = isDefaultTerminal(lanes[curIdx].ID)
		}
		curIdx = -1
		explicitTerminal = false
	}

	addLane := func(id string) {
		finalizeCurrent()
		id = unquoteYAML(strings.TrimSpace(id))
		if !validLaneName(id) {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		lanes = append(lanes, board.Lane{ID: id})
		curIdx = len(lanes) - 1
	}

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(rawLine, " ") && !strings.HasPrefix(rawLine, "\t") {
			if trimmed == "lanes:" {
				inLanes = true
			} else {
				finalizeCurrent()
				inLanes = false
			}
			continue
		}
		if !inLanes {
			continue
		}
		if rest, ok := strings.CutPrefix(trimmed, "- "); ok {
			rest = strings.TrimSpace(rest)
			if k, v, hasKV := strings.Cut(rest, ":"); hasKV && strings.TrimSpace(k) == "id" {
				addLane(v)
			} else {
				addLane(rest)
			}
			continue
		}
		if curIdx < 0 {
			continue
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "name":
			lanes[curIdx].Name = unquoteYAML(strings.TrimSpace(v))
		case "terminal":
			if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
				lanes[curIdx].Terminal = b
				explicitTerminal = true
			}
		}
	}
	finalizeCurrent()
	for i := range lanes {
		lanes[i].Order = i
	}
	return lanes
}

func cloneItems(docs []ticketDoc) []board.Item {
	items := make([]board.Item, len(docs))
	for i, d := range docs {
		items[i] = d.item.Clone()
	}
	return items
}

func actorAuthor(actor board.Actor) string {
	if s := strings.TrimSpace(actor.Handle); s != "" {
		return s
	}
	if s := strings.TrimSpace(actor.AgentID); s != "" {
		return s
	}
	return strings.TrimSpace(actor.UserID)
}

func hasLane(lanes []board.Lane, laneID string) bool {
	return slices.ContainsFunc(lanes, func(l board.Lane) bool { return l.ID == laneID })
}
