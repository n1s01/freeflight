package tui

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/ui"
)

// The conversation as blocks: each knows how to draw itself at a width and keeps what it drew until it changes,
// so a long session costs only the blocks that moved.

const (
	dot     = "⏺ "
	elbow   = "  ⎿  "
	under   = "     "
	shown   = 4 // lines of a command's output before "… +N lines"
	failTop = 6 // lines from the end of a failed command's output
	fullMax = 500
)

type blockKind int

const (
	bBanner blockKind = iota
	bUser
	bText
	bThinking
	bTool
	bInfo
	bNotice
	bDone
	bEdit
	bShell
)

type block struct {
	kind    blockKind
	text    string // what was said; for info, already styled
	style   string // notice: dim, warn, err
	open    bool   // a reply or thinking still being streamed
	name    string // tool
	args    M
	result  string
	done    bool
	output  string // file the running command writes to
	started time.Time
	rc      int  // shell
	cont    bool // text: the rest of a reply whose first part is already in the scrollback

	width int
	exp   bool
	lines []string
	dirty bool
	// streamed text: the part up to the last finished paragraph, rendered once
	stableLen   int
	stableLines []string
}

type transcript struct {
	blocks   []*block
	s        ui.Styles
	expanded bool // ctrl+o: thinking, every command's whole output
	thinking string
	frame    int  // running tools blink with it
	flushed  int  // blocks already printed into the terminal's scrollback
	printed  bool // anything printed since the terminal was last cleared
}

func (t *transcript) add(b *block) *block {
	b.dirty = true
	t.blocks = append(t.blocks, b)
	return b
}

func (t *transcript) last() *block {
	if len(t.blocks) == 0 {
		return nil
	}
	return t.blocks[len(t.blocks)-1]
}

// openText is the reply being streamed, if the last block is one.
func (t *transcript) openOf(kind blockKind) *block {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		b := t.blocks[i]
		if b.kind == kind && b.open {
			return b
		}
		if b.kind != bThinking && b.kind != bText {
			break
		}
	}
	return nil
}

func (t *transcript) closeOpen() {
	for _, b := range t.blocks {
		if b.open {
			b.open, b.dirty = false, true
		}
	}
}

// dropOpen takes back what a failed attempt had streamed: the retry streams the whole reply again.
func (t *transcript) dropOpen() {
	kept := t.blocks[:t.flushed]
	for _, b := range t.blocks[t.flushed:] {
		if !b.open {
			kept = append(kept, b)
		}
	}
	t.blocks = kept
}

func (t *transcript) runningTool() *block {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		if b := t.blocks[i]; b.kind == bTool && !b.done {
			return b
		}
	}
	return nil
}

// lines draws the whole conversation at width: blocks with a blank line between them.
func (t *transcript) lines(width int) []string {
	var out []string
	first := true
	for _, b := range t.blocks {
		ls := t.render(b, width)
		if len(ls) == 0 {
			continue
		}
		if !first {
			out = append(out, "")
		}
		first = false
		out = append(out, ls...)
	}
	return out
}

func (t *transcript) render(b *block, width int) []string {
	live := (b.kind == bTool && !b.done) || b.open
	if !live && !b.dirty && b.width == width && b.exp == t.expanded {
		return b.lines
	}
	b.lines = t.draw(b, width)
	b.width, b.exp, b.dirty = width, t.expanded, false
	return b.lines
}

// hang puts lead before the first line of text and pad before the others, wrapping it to width.
func hang(lead, pad, text string, width int) []string {
	room := max(width-xansi.StringWidth(pad), 10)
	var out []string
	for i, line := range strings.Split(xansi.Wrap(text, room, ""), "\n") {
		if i == 0 {
			out = append(out, lead+line)
		} else {
			out = append(out, pad+line)
		}
	}
	return out
}

func indent(lead, pad string, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if i == 0 {
			out[i] = lead + l
		} else {
			out[i] = pad + l
		}
	}
	return out
}

// stablePrefix is where the streamed text can be cut: after its last finished paragraph outside a code fence.
func stablePrefix(text string) int {
	cut := 0
	fence := false
	pos := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = !fence
			if !fence && strings.HasSuffix(line, "\n") {
				cut = pos + len(line)
			}
		} else if !fence && trimmed == "" && strings.HasSuffix(line, "\n") && pos > 0 {
			cut = pos + len(line)
		}
		pos += len(line)
	}
	return cut
}

func (t *transcript) markdown(b *block, width int) []string {
	room := max(width-2, 20)
	if !b.open {
		return strings.Split(ui.Markdown(t.s.P, ui.Clean(b.text), room), "\n")
	}
	// While it streams, only the new paragraph is drawn again: Markdown of the finished ones is kept.
	cut := stablePrefix(b.text)
	if cut != b.stableLen || b.width != width {
		b.stableLen = cut
		b.stableLines = nil
		if cut > 0 {
			b.stableLines = strings.Split(ui.Markdown(t.s.P, ui.Clean(b.text[:cut]), room), "\n")
		}
	}
	out := append([]string(nil), b.stableLines...)
	if tail := strings.TrimLeft(b.text[cut:], "\n"); tail != "" {
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, strings.Split(xansi.Wrap(ui.Clean(tail), room, ""), "\n")...)
	}
	return out
}

var spinnerGlyphs = []string{"·", "✢", "✳", "✶", "✻", "✽", "✻", "✶", "✳", "✢"}

func (t *transcript) draw(b *block, width int) []string {
	s := t.s
	switch b.kind {
	case bBanner:
		return strings.Split(b.text, "\n")
	case bUser:
		lines := strings.Split(ui.Clean(b.text), "\n")
		if len(lines) > 12 && !t.expanded {
			lines = append(append(lines[:6:6], fmt.Sprintf("… +%d lines", len(lines)-9)), lines[len(lines)-3:]...)
		}
		var out []string
		for i, l := range lines {
			lead, pad := "  ", "  "
			if i == 0 {
				lead = "> "
			}
			for _, w := range hang(lead, pad, l, width-1) {
				out = append(out, s.Dim.Render(w))
			}
		}
		return out
	case bText:
		md := t.markdown(b, width)
		if b.cont {
			return indent("  ", "  ", md)
		}
		return indent(s.Bold.Render(dot), "  ", md)
	case bThinking:
		if !t.expanded && t.thinking != "full" {
			return nil
		}
		head := s.Italic.Render("✻ Thinking…")
		body := hang("  ", "  ", ui.Clean(strings.TrimSpace(b.text)), width-1)
		for i := range body {
			body[i] = s.Italic.Render(body[i])
		}
		return append([]string{head}, body...)
	case bTool:
		return t.drawTool(b, width)
	case bInfo:
		return indent(elbow, under, strings.Split(b.text, "\n"))
	case bNotice:
		st := s.Dim
		mark := "  ⎿  "
		switch b.style {
		case "warn":
			st, mark = s.Warn, "  ⚠  "
		case "err":
			st, mark = s.Err, "  ✗  "
		}
		var out []string
		for _, l := range hang(mark, under, ui.Clean(b.text), width-1) {
			out = append(out, st.Render(l))
		}
		return out
	case bDone:
		return []string{s.Dim.Render("✻ " + b.text)}
	case bEdit:
		return hang(s.Accent.Render(dot), "  ", b.text, width-1)
	case bShell:
		head := s.Shell.Bold(true).Render("! ") + s.Shell.Render(ui.Clean(b.args["command"].(string)))
		lines := strings.Split(strings.TrimRight(ui.Clean(b.result), "\n"), "\n")
		if strings.TrimSpace(b.result) == "" {
			lines = []string{"(No content)"}
		}
		limit := 40
		if t.expanded {
			limit = fullMax
		}
		if len(lines) > limit {
			lines = append([]string{fmt.Sprintf("… +%d earlier lines", len(lines)-limit+1)},
				lines[len(lines)-limit+1:]...)
		}
		for i := range lines {
			lines[i] = s.Dim.Render(ui.Fit(lines[i], width-6))
		}
		if b.rc != 0 {
			lines = append(lines, s.Err.Render(fmt.Sprintf("exit %d", b.rc)))
		}
		return append([]string{head}, indent(elbow, under, lines)...)
	}
	return nil
}

func (t *transcript) drawTool(b *block, width int) []string {
	s := t.s
	command := strings.TrimSpace(ui.Clean(jx.Text(b.args["command"])))
	cmdLines := strings.Split(command, "\n")
	name := "Bash"
	if b.name != "bash" {
		name = b.name
	}
	more := ""
	if len(cmdLines) > 1 {
		more = s.Dim.Render(fmt.Sprintf(" +%d lines", len(cmdLines)-1))
	}
	room := width - 2 - len(name) - 2 - xansi.StringWidth(more) - 1
	head := s.Bold.Render(name) + s.Dim.Render("(") + ui.Fit(cmdLines[0], max(room, 10)) + s.Dim.Render(")") + more
	body, ok, status := ui.BashParts(b.result)
	mark := s.OK.Render(dot)
	switch {
	case !b.done:
		mark = s.Accent.Render(dot)
		if t.frame%10 >= 5 {
			mark = "  "
		}
	case b.result == ui.Stopped:
		mark = s.Dim.Render(dot)
	case !ok:
		mark = s.Err.Render(dot)
	}
	out := []string{mark + head}
	if t.expanded && len(cmdLines) > 1 {
		for _, l := range cmdLines[1:] {
			out = append(out, "    "+s.Dim.Render(ui.Fit(l, width-5)))
		}
	}
	var lines []string
	switch {
	case !b.done:
		lines = []string{s.Dim.Render("Running… " + ui.Duration(time.Since(b.started)))}
		for _, l := range tailOf(b.output, jx.Text(b.args["command"]), 3) {
			lines = append(lines, s.Dim.Render(ui.Fit(l, width-6)))
		}
		return append(out, indent(elbow, under, lines)...)
	case b.result == ui.Stopped:
		return append(out, indent(elbow, under, []string{s.Err.Render("Interrupted")})...)
	}
	raw := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if strings.TrimSpace(body) == "" {
		raw = nil
	}
	limit, fromEnd := shown, !ok
	if !ok {
		limit = failTop
	}
	if t.expanded {
		limit = fullMax
	}
	if len(raw) > limit {
		cut := len(raw) - limit
		hint := fmt.Sprintf("… +%d lines (ctrl+o to expand)", cut)
		if t.expanded {
			hint = fmt.Sprintf("… +%d lines", cut)
		}
		if fromEnd {
			raw = append([]string{hint}, raw[cut:]...)
		} else {
			raw = append(raw[:limit:limit], hint)
		}
	}
	for _, l := range raw {
		lines = append(lines, s.Dim.Render(ui.Fit(l, width-6)))
	}
	if len(lines) == 0 {
		lines = []string{s.Dim.Render("(No content)")}
	}
	if !ok {
		lines = append(lines, s.Err.Render(status))
	}
	return append(out, indent(elbow, under, lines)...)
}

// ---- events from the agent ----------------------------------------------------------------------------------- //

// activity is what the status line says while the model works.
type activity struct {
	phase    string // thinking, writing, tool, compacting
	since    time.Time
	title    string // the reasoning step under way
	summary  string
	retrying string
	retryAt  time.Time
	heard    bool
	streamed int
}

var titleRe = regexp.MustCompile(`(?s)^\s*\*\*(.+?)\*\*`)

func (t *transcript) event(act *activity, kind string, data M) {
	switch kind {
	case "model_call":
		t.closeOpen()
		act.phase, act.since, act.heard, act.retrying, act.title, act.summary = "thinking", time.Now(), false, "",
			"", ""
	case "retry", "transport_fallback":
		t.dropOpen()
		reason := jx.Text(data["reason"])
		if kind == "transport_fallback" {
			reason = jx.Text(data["message"])
		}
		if st := data["status"]; st != nil && jx.Truthy(st) {
			reason = fmt.Sprintf("HTTP %v", st)
		}
		act.retrying = reason
		wait, _ := jx.Float(data["wait_s"])
		act.retryAt = time.Now().Add(time.Duration(wait * float64(time.Second)))
		if kind == "transport_fallback" {
			t.add(&block{kind: bNotice, text: reason, style: "warn"})
		}
	case "stream":
		act.heard, act.retrying = true, ""
		d := jx.Map(data, "data")
		delta := jx.Str(d, "delta")
		switch jx.Str(data, "event") {
		case "response.output_text.delta":
			act.phase = "writing"
			act.streamed += len(delta)
			b := t.openOf(bText)
			if b == nil {
				t.closeOpen()
				b = t.add(&block{kind: bText, open: true})
			}
			b.text += delta
		case "response.reasoning_summary_text.delta":
			act.streamed += len(delta)
			act.summary += delta
			if m := titleRe.FindStringSubmatch(act.summary); m != nil {
				act.title = strings.TrimSpace(m[1])
			}
			b := t.openOf(bThinking)
			if b == nil {
				b = t.add(&block{kind: bThinking, open: true})
			}
			b.text += delta
		case "response.reasoning_summary_part.done":
			if b := t.openOf(bThinking); b != nil {
				b.text += "\n\n"
			}
			act.summary = ""
		case "response.output_item.done", "response.completed":
			t.closeOpen()
		}
	case "tool_start":
		t.closeOpen()
		act.phase, act.since, act.title = "tool", time.Now(), ""
		t.add(&block{kind: bTool, name: jx.Str(data, "name"), args: jx.Map(data, "args"),
			output: jx.Str(data, "output"), started: time.Now()})
	case "tool_end":
		if b := t.runningTool(); b != nil {
			b.result, b.done, b.dirty = jx.Text(data["result"]), true, true
		}
		act.phase, act.since = "thinking", time.Now()
	case "compaction_start":
		act.phase = "compacting"
	case "compaction", "compaction_failed":
		style := "dim"
		if jx.Truthy(data["error"]) {
			style = "warn"
		}
		t.add(&block{kind: bNotice, text: session.CompactionNote(data), style: style})
		act.phase = "thinking"
	case "transcript_edit":
		t.closeOpen()
		if viewed := jx.List(data, "viewed"); len(viewed) > 0 {
			t.add(&block{kind: bEdit, text: "Viewed " + session.ViewedNote(viewed)})
			return
		}
		who := "The model edited its own context"
		if jx.Str(data, "when") == "between turns" {
			who = "You edited the context"
		}
		t.add(&block{kind: bEdit, text: t.s.Bold.Render(who) + t.s.Dim.Render(" · "+session.EditNote(data))})
	case "delivered":
		t.closeOpen()
		t.add(&block{kind: bUser, text: jx.Text(data["text"])})
	}
}

// stopTools marks commands still running as stopped (the person pressed Esc).
func (t *transcript) stopTools() {
	for _, b := range t.blocks {
		if b.kind == bTool && !b.done {
			b.result, b.done, b.dirty = ui.Stopped, true, true
		}
	}
	t.closeOpen()
}

// tailOf is the last lines a running command has written to its output file.
func tailOf(path, command string, limit int) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	off := max(st.Size()-16384, 0)
	buf := make([]byte, st.Size()-off)
	_, _ = f.ReadAt(buf, off)
	text := string(buf)
	if off == 0 {
		text = strings.TrimPrefix(text, "$ "+command+"\n")
	}
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if i := strings.LastIndex(l, "\r"); i >= 0 {
			l = l[i+1:]
		}
		if strings.TrimSpace(l) != "" {
			lines = append(lines, ui.Clean(l))
		}
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}
