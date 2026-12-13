package ui

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/session"
)

type M = map[string]any

var titleRe = regexp.MustCompile(`(?s)^\s*\*\*(.+?)\*\*\s*`)

// call is one shell command of a run: its result is "" while it runs.
type call struct {
	command string
	args    M
	result  string
	done    bool
}

// Thread shows what the agent does as lines printed once, top to bottom. Live (the interactive interface): a run
// of shell commands is kept back while it goes on, for the live area to draw (Running), and printed as its summary
// line once something else comes; otherwise each command's header is printed when it starts.
type Thread struct {
	S        Styles
	Width    int
	Live     bool
	Thinking string // titles | full | off
	Print    func(string)

	open      string // "text" or "reasoning" while streamed lines are in progress
	partial   string
	md        []string
	fence     bool
	inReply   bool
	printed   bool
	inTurn    bool
	summary   string
	shownFrom int
	title     string
	Group     []*call
	Phase     string // thinking | writing | tool
	PhaseT0   time.Time
	Tool      M // the running tool's args
	ToolFile  string
	Retrying  string
	RetryAt   time.Time
	Heard     bool
	Server    string
	Streamed  int // characters streamed this turn

	lastOut  string
	LastFull string // the last command's whole output, for ctrl+o
}

// NewThread makes a thread printing to print.
func NewThread(s Styles, width int, live bool, print func(string)) *Thread {
	return &Thread{S: s, Width: width, Live: live, Thinking: "titles", Print: print, Server: "the server"}
}

func (t *Thread) width() int {
	if t.Width < 30 {
		return 80
	}
	return t.Width
}

func (t *Thread) lead() string {
	if t.inTurn {
		return t.S.Rule.Render(Pipe + "  ")
	}
	return "  "
}

// gutter prints text wrapped to the width, first behind mark and then behind rest on every line.
func (t *Thread) gutter(mark, rest, text string) string {
	room := t.width() - xansi.StringWidth(rest)
	wrapped := xansi.Wrap(text, max(room, 20), "")
	lines := strings.Split(wrapped, "\n")
	for i := range lines {
		if i == 0 {
			lines[i] = mark + lines[i]
		} else {
			lines[i] = rest + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func (t *Thread) gap(kind string, aside bool) {
	if !(aside && t.Running()) {
		t.EndGroup()
	}
	if kind != "reply" {
		t.inReply = false
	}
	if t.printed {
		if t.inTurn {
			t.Print(t.S.Rule.Render(Pipe))
		} else {
			t.Print("")
		}
	}
	t.printed = true
}

// Running: a shell command of the current run has not ended.
func (t *Thread) Running() bool {
	return len(t.Group) > 0 && !t.Group[len(t.Group)-1].done
}

// ---- Markdown ------------------------------------------------------------------------------------------------ //

func (t *Thread) markdown(text string) string { return Markdown(t.S.P, text, t.width()-6) }

var (
	mdMu    sync.Mutex
	mdCache = map[string]*glamour.TermRenderer{}
)

// Markdown renders text for a terminal width cells wide, in the palette's colours. Renderers are kept per palette
// and width: making one parses the whole style sheet.
func Markdown(p Palette, text string, width int) string {
	width = max(width, 20)
	key := fmt.Sprintf("%s/%d", p.Name, width)
	mdMu.Lock()
	defer mdMu.Unlock()
	r := mdCache[key]
	if r == nil {
		cfg := styles.DarkStyleConfig
		if p.Name == "light" {
			cfg = styles.LightStyleConfig
		}
		zero := uint(0)
		accent := p.Accent
		cfg.Document.Margin = &zero
		cfg.Document.BlockPrefix, cfg.Document.BlockSuffix = "", ""
		cfg.CodeBlock.Margin = &zero
		cfg.H1.Prefix, cfg.H1.Suffix = "", ""
		cfg.H1.StylePrimitive.BackgroundColor = nil
		cfg.H1.StylePrimitive.Color = &accent
		cfg.Code.StylePrimitive.Color = &accent
		cfg.Code.StylePrimitive.BackgroundColor = nil
		cfg.Code.StylePrimitive.Prefix, cfg.Code.StylePrimitive.Suffix = "", ""
		var err error
		r, err = glamour.NewTermRenderer(glamour.WithStyles(cfg), glamour.WithWordWrap(width),
			glamour.WithPreservedNewLines())
		if err != nil {
			return text
		}
		mdCache[key] = r
	}
	out, err := r.Render(text)
	if err != nil {
		return text
	}
	return strings.Trim(out, "\n")
}

var _ ansi.StyleConfig // glamour's style types are what WithStyles takes

// ---- streamed text ------------------------------------------------------------------------------------------- //

// CloseLine ends the streamed text: the line in progress and the Markdown block waiting are printed.
func (t *Thread) CloseLine() {
	if t.open != "" {
		if t.partial != "" {
			t.emit(t.partial, t.open)
		}
		t.partial, t.open = "", ""
	}
	t.flushMD()
}

func (t *Thread) flushMD() {
	if len(t.md) == 0 {
		return
	}
	text := strings.Join(t.md, "\n")
	t.md, t.fence = nil, false
	t.Reply(text)
}

// Reply prints text as Markdown on a branch of the thread.
func (t *Thread) Reply(text string) {
	rest := t.S.Rule.Render(Pipe + "  ")
	mark := rest
	if t.inReply {
		t.Print(t.S.Rule.Render(Pipe))
	} else {
		t.gap("reply", false)
		t.inReply = true
		mark = t.S.Rule.Render(Branch)
	}
	body := t.markdown(Clean(text))
	lines := strings.Split(body, "\n")
	for i := range lines {
		if i == 0 {
			lines[i] = mark + lines[i]
		} else {
			lines[i] = rest + lines[i]
		}
	}
	t.Print(strings.Join(lines, "\n"))
}

// Partial is the reply line being streamed, for a live area to show before it completes.
func (t *Thread) Partial() string {
	if t.open != "text" {
		return ""
	}
	lines := append(append([]string(nil), t.md...), t.partial)
	return strings.Join(lines, "\n")
}

func (t *Thread) write(text, kind string) {
	if t.open != kind {
		t.CloseLine()
		t.open = kind
	}
	if kind == "text" {
		t.Phase = "writing"
	}
	t.partial += text
	for {
		i := strings.IndexByte(t.partial, '\n')
		if i < 0 {
			break
		}
		line := t.partial[:i]
		t.partial = t.partial[i+1:]
		t.emit(line, kind)
	}
}

// emit: reply text is rendered as Markdown a block at a time, at a blank line or when a code fence closes.
func (t *Thread) emit(line, kind string) {
	if kind == "reasoning" {
		t.flushMD()
		if strings.TrimSpace(line) != "" {
			t.Print(t.gutter(t.S.Rule.Render(Pipe+" "), t.S.Rule.Render(Pipe+" "), t.S.Italic.Render(Clean(line))))
		}
		return
	}
	s := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(s, "```") || strings.HasPrefix(s, "~~~"):
		t.md = append(t.md, line)
		t.fence = !t.fence
		if !t.fence {
			t.flushMD()
		}
	case t.fence:
		t.md = append(t.md, line)
	case s == "":
		t.flushMD()
	default:
		t.md = append(t.md, line)
	}
}

func (t *Thread) findTitle(final bool) {
	if t.title != "" {
		return
	}
	if m := titleRe.FindStringSubmatchIndex(t.summary); m != nil {
		t.title, t.shownFrom = strings.TrimSpace(t.summary[m[2]:m[3]]), m[1]
	} else if final && strings.TrimSpace(t.summary) != "" {
		first := strings.SplitN(strings.TrimSpace(t.summary), "\n", 2)[0]
		t.title = first
		if len(first) > 100 {
			t.title = first[:100]
		}
		t.shownFrom = strings.Index(t.summary, first) + len(first)
	}
}

// Settle: a reasoning step has ended. Titles mode leaves one line in the past tense ("◇ Clarified …"), full mode
// adds the paragraph, off shows nothing. The interactive conversation leaves thinking out unless it is full.
func (t *Thread) Settle(finished bool) {
	t.findTitle(true)
	title, body := t.title, ""
	if t.shownFrom <= len(t.summary) {
		body = strings.TrimSpace(t.summary[t.shownFrom:])
	}
	t.title, t.summary, t.shownFrom = "", "", 0
	if title == "" || t.Thinking == "off" || (t.Live && t.Thinking != "full") {
		return
	}
	t.CloseLine()
	t.gap("reasoning", false)
	if finished {
		title = PastTense(title)
	}
	t.Print(" ◇ " + Clean(title))
	if t.Thinking == "full" {
		for _, line := range strings.Split(body, "\n") {
			if strings.TrimSpace(line) != "" {
				t.Print(t.gutter(t.S.Rule.Render(Pipe+" "), t.S.Rule.Render(Pipe+" "), t.S.Italic.Render(Clean(line))))
			}
		}
	}
}

// Doing is what the model is doing right now, for the activity line.
func (t *Thread) Doing() string {
	if t.Tool != nil {
		return "Running"
	}
	if t.Retrying != "" {
		left := int(time.Until(t.RetryAt).Seconds() + 0.999)
		if left > 0 {
			return fmt.Sprintf("Retrying in %ds · %s", left, t.Retrying)
		}
		return "Retrying now · " + t.Retrying
	}
	if t.Phase == "thinking" && !t.Heard && time.Since(t.PhaseT0) > WaitNote {
		return "Waiting for " + t.Server + " to answer"
	}
	if t.title != "" {
		return t.title
	}
	if t.Phase == "writing" {
		return "Writing"
	}
	return "Thinking"
}

// ---- people and notices -------------------------------------------------------------------------------------- //

// User prints what the person sent, on a band across the width; it opens a turn.
func (t *Thread) User(text string, attachments []string) {
	t.CloseLine()
	t.gap("user", false)
	lines := strings.Split(text, "\n")
	if len(lines) > 12 { // the end stays in sight: a question asked after a long paste is there
		lines = append(append(lines[:6:6], fmt.Sprintf("… %d more lines", len(lines)-9)), lines[len(lines)-3:]...)
	}
	for i := range lines {
		lines[i] = Clean(lines[i])
	}
	for _, a := range attachments {
		lines = append(lines, "⎿  "+a)
	}
	w := t.width()
	var out []string
	for i, line := range strings.Split(xansi.Wrap(strings.Join(lines, "\n"), w-4, ""), "\n") {
		mark := "   "
		if i == 0 {
			mark = " › "
		}
		pad := w - 3 - xansi.StringWidth(line)
		out = append(out, t.S.Band.Render(mark+line+strings.Repeat(" ", max(pad, 0))))
	}
	t.Print(strings.Join(out, "\n"))
	t.inTurn = true
}

// Command prints a slash command as it was typed: a word to Freeflight, not the start of a turn.
func (t *Thread) Command(text string) {
	t.CloseLine()
	t.gap("command", true)
	t.Print(t.S.AccentBold.Render(" › ") + Clean(text))
}

// Info prints a command's answer under it.
func (t *Thread) Info(text string) {
	t.CloseLine()
	lead := t.lead()
	t.Print(t.gutter(lead, lead, text))
	t.printed = true
}

// Notice prints a line said aside: a warning, a hint.
func (t *Thread) Notice(text string, style string) {
	t.CloseLine()
	t.gap("notice", true)
	st := t.S.Dim
	switch style {
	case "warn":
		st = t.S.Warn
	case "err":
		st = t.S.Err
	}
	lead := t.lead()
	t.Print(t.gutter(lead, lead, st.Render(Clean(text))))
}

// CloseTurn ends the thread with its closing branch: the turn's receipt, or what went wrong.
func (t *Thread) CloseTurn(text string) {
	t.CloseLine()
	t.gap("done", false)
	t.Print(t.gutter(t.S.Rule.Render(Close), "    ", text))
	t.inTurn = false
}

// Done closes a turn that went well.
func (t *Thread) Done(took time.Duration) {
	t.CloseTurn(t.S.OK.Render("✓ ") + t.S.Dim.Render("Worked for "+Duration(took)))
}

// Interrupted closes a turn the person stopped.
func (t *Thread) Interrupted() {
	if t.Running() {
		g := t.Group[len(t.Group)-1]
		g.result, g.done = Stopped, true
	}
	t.Settle(false)
	t.CloseTurn(t.S.Err.Render("Interrupted") + t.S.Dim.Render(" · tell the model what to do instead"))
}

// ---- tools --------------------------------------------------------------------------------------------------- //

func (t *Thread) header(name string, args M, meta string, lead string) string {
	edge := min(t.width(), 110) - 1
	room := edge - xansi.StringWidth(lead)
	if meta != "" {
		room -= xansi.StringWidth(meta) + 2
	}
	var line string
	if name == "bash" {
		lines := strings.Split(strings.TrimSpace(Clean(jx.Text(args["command"]))), "\n")
		notes := ""
		if len(lines) > 1 {
			s := ""
			if len(lines) > 2 {
				s = "s"
			}
			notes += fmt.Sprintf(" +%d line%s", len(lines)-1, s)
		}
		if to, ok := jx.Float(args["timeout_s"]); ok && to > 0 {
			notes += " · timeout " + Duration(time.Duration(to*float64(time.Second)))
		}
		line = t.S.Shell.Render("$ ") + Fit(lines[0], max(room-2-len(notes), 12)) + t.S.Dim.Render(notes)
	} else {
		raw, _ := json.Marshal(args)
		line = t.S.Bold.Render(name) + "(" + Fit(Clean(string(raw)), max(room-len(name)-2, 12)) + ")"
	}
	out := t.S.Rule.Render(lead) + line
	if meta != "" {
		out += strings.Repeat(" ", max(2, edge-xansi.StringWidth(out)-xansi.StringWidth(meta))) + meta
	}
	return out
}

func (t *Thread) elbow(lines []string, st func(...string) string) string {
	var out []string
	for _, line := range lines {
		out = append(out, t.S.Rule.Render(Indent)+st(Fit(Clean(line), t.width()-len(Indent)-1)))
	}
	return strings.Join(out, "\n")
}

func (t *Thread) outputLines(body, status string, keep int) {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if strings.TrimSpace(body) == "" {
		lines = []string{"(no output)"}
	}
	if len(lines) > keep {
		head, tail := keep/2, keep-keep/2-1
		more := fmt.Sprintf("… +%d lines", len(lines)-head-tail)
		if t.Live {
			more += " (ctrl+o for all of it)"
		}
		lines = append(append(append([]string(nil), lines[:head]...), more), lines[len(lines)-tail:]...)
	}
	out := t.elbow(lines, t.S.Dim.Render)
	if status != "" {
		out += "\n" + t.S.Rule.Render(Indent) + t.S.Err.Render(Clean(status))
	}
	t.Print(out)
}

// ToolStart: a tool call begins.
func (t *Thread) ToolStart(name string, args M, output string) {
	t.CloseLine()
	t.Tool, t.Phase, t.PhaseT0, t.ToolFile = args, "tool", time.Now(), output
	if t.Live && name == "bash" {
		if len(t.Group) == 0 {
			t.gap("tool", false)
		}
		t.Group = append(t.Group, &call{command: jx.Text(args["command"]), args: args})
		return
	}
	if t.Live {
		return
	}
	t.gap("tool", false)
	t.Print(t.header(name, args, "", Branch))
}

// ToolEnd: a tool call ended with result.
func (t *Thread) ToolEnd(name string, args M, result string) {
	t.Tool, t.Phase, t.PhaseT0, t.ToolFile, t.Heard = nil, "thinking", time.Now(), "", true
	t.LastFull = result
	body, ok, status := BashParts(result)
	switch {
	case name == "bash" && t.Live && len(t.Group) > 0:
		for _, c := range t.Group {
			if !c.done {
				c.result, c.done = result, true
				break
			}
		}
	case name == "bash":
		shown := ""
		if !ok {
			shown = status
		}
		t.outputLines(body, shown, 6)
	default:
		lines := strings.Split(result, "\n")
		if len(lines) > 3 {
			lines = lines[:3]
		}
		if t.Live {
			t.gap("tool", false)
			t.Print(t.header(name, args, "", Branch))
		}
		t.Print(t.elbow(lines, t.S.Dim.Render))
	}
}

// GroupText is the run of shell commands: "Ran 2 shell commands" once done, "Running …" while one runs; a command
// that failed stays in sight under it with the end of its output. expanded: every command with its whole output.
func (t *Thread) GroupText(expanded bool) string {
	if len(t.Group) == 0 {
		return ""
	}
	if expanded {
		return t.groupDetail()
	}
	var commands []string
	var failed []*call
	stopped := false
	for _, c := range t.Group {
		commands = append(commands, c.command)
		if c.done && c.result == Stopped {
			stopped = true
		} else if _, ok, _ := BashParts(c.result); c.done && !ok {
			failed = append(failed, c)
		}
	}
	running := t.Running()
	line := SummaryText(commands, running, func(s string) string { return t.S.Bold.Render(s) })
	if !running {
		line = t.S.Dim.Render(line)
	}
	if len(failed) > 0 {
		line += t.S.Err.Render(fmt.Sprintf(" · %d failed", len(failed)))
	}
	if stopped {
		line += t.S.Dim.Render(" · stopped")
	}
	out := []string{t.gutter(t.S.Rule.Render(Branch), t.S.Rule.Render(Pipe+"  "), line)}
	for i, c := range failed {
		if i == FailedShown {
			out = append(out, t.S.Rule.Render(Pipe+"    ")+t.S.Dim.Render(fmt.Sprintf("… and %d more failed",
				len(failed)-FailedShown)))
			break
		}
		body, _, status := BashParts(c.result)
		out = append(out, t.header("bash", c.args, t.S.Err.Render(status), Pipe+"    "))
		hint := ""
		if t.Live {
			hint = " (ctrl+o for all of it)"
		}
		for _, l := range TailLines(body, FailedLines, hint) {
			out = append(out, t.S.Rule.Render(Pipe+"      ")+t.S.Dim.Render(Fit(Clean(l), t.width()-9)))
		}
	}
	return strings.Join(out, "\n")
}

func (t *Thread) groupDetail() string {
	var out []string
	for i, c := range t.Group {
		if i > 0 {
			out = append(out, t.S.Rule.Render(Pipe))
		}
		if !c.done {
			out = append(out, t.header("bash", c.args, t.S.Accent.Render("running"), Branch))
			continue
		}
		body, ok, status := BashParts(c.result)
		st := t.S.Dim
		if !ok {
			st = t.S.Err
		}
		out = append(out, t.header("bash", c.args, st.Render(status), Branch))
		lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
		if len(lines) > 500 {
			lines = append(lines[:500], fmt.Sprintf("… +%d lines", len(lines)-500))
		}
		out = append(out, t.elbow(lines, t.S.Dim.Render))
	}
	return strings.Join(out, "\n")
}

// EndGroup: the run of commands is over and is printed as its summary line.
func (t *Thread) EndGroup() {
	if len(t.Group) == 0 {
		return
	}
	text := t.GroupText(false)
	t.Group = nil
	t.Print(text)
}

// ---- events -------------------------------------------------------------------------------------------------- //

// Event shows one event of the agent's observer.
func (t *Thread) Event(kind string, data M) {
	switch kind {
	case "model_call":
		t.Settle(true)
		t.inReply = false
		t.Retrying, t.Heard = "", false
		t.Phase, t.PhaseT0 = "thinking", time.Now()
	case "retry":
		t.retry(data, false)
	case "transport_fallback":
		t.retry(M{"reason": data["message"], "detail": data["detail"], "wait_s": 0}, true)
	case "stream":
		t.Retrying, t.Heard = "", true
		event, d := jx.Str(data, "event"), jx.Map(data, "data")
		delta := jx.Str(d, "delta")
		switch event {
		case "response.output_text.delta":
			t.Settle(true)
			t.Streamed += len(delta)
			t.write(delta, "text")
		case "response.reasoning_summary_part.added":
			t.Settle(true)
		case "response.reasoning_summary_text.delta":
			t.Streamed += len(delta)
			t.summary += delta
			t.findTitle(false)
		case "response.reasoning_summary_part.done":
			t.findTitle(true)
		case "response.output_item.done", "response.completed":
			t.Settle(true)
			if t.open != "" {
				t.CloseLine()
			}
		}
	case "tool_start":
		t.Settle(true)
		t.ToolStart(jx.Str(data, "name"), jx.Map(data, "args"), jx.Str(data, "output"))
	case "tool_end":
		t.ToolEnd(jx.Str(data, "name"), jx.Map(data, "args"), jx.Text(data["result"]))
	case "compaction_start":
		t.Phase = "compacting"
	case "compaction", "compaction_failed":
		style := "dim"
		if jx.Truthy(data["error"]) {
			style = "warn"
		}
		t.Notice(session.CompactionNote(data), style)
	case "transcript_edit":
		t.CloseLine()
		if viewed := jx.List(data, "viewed"); len(viewed) > 0 {
			t.gap("tool", false)
			t.Print(t.S.Rule.Render(Branch) + t.S.Accent.Render("◉ ") + "Viewed " + session.ViewedNote(viewed))
			return
		}
		t.gap("edit", false)
		who := "The model edited its own context"
		if jx.Str(data, "when") == "between turns" {
			who = "You edited the context"
		}
		t.Print(" ◆ " + t.S.Bold.Render(who) + t.S.Dim.Render(" · ") + session.EditNote(data))
	case "delivered":
		t.User(jx.Text(data["text"]), nil)
	}
}

func (t *Thread) retry(data M, fallback bool) {
	streamed := t.partial != "" || len(t.md) > 0 || t.open != ""
	t.partial, t.open, t.md, t.fence = "", "", nil, false
	t.summary, t.shownFrom, t.title = "", 0, ""
	reason := jx.Text(data["reason"])
	status := reason
	switch {
	case jx.Truthy(data["status"]):
		status = fmt.Sprintf("HTTP %v", data["status"])
	case strings.Contains(reason, "cut"):
		status = "connection cut"
	case strings.Contains(reason, "refused"):
		status = "connection refused"
	case strings.Contains(reason, "answer") || strings.Contains(reason, "reach"):
		status = "no answer"
	case reason == "":
		status = "failed"
	}
	detail := jx.Text(data["detail"])
	if strings.Contains(reason, "refused") && !jx.Truthy(data["status"]) {
		detail = "is the server running at " + t.Server + "?"
	}
	t.Retrying = status
	if detail != "" {
		t.Retrying += ": " + detail
	}
	attempt := jx.Int(data["attempt"])
	if attempt == 0 {
		attempt = 1
	}
	count := fmt.Sprintf("attempt %d", attempt+1)
	if data["max_retries"] != nil {
		count = fmt.Sprintf("%v retry %d/%v", orStr(data["layer"], "stream"), attempt, data["max_retries"])
	}
	if jx.Truthy(data["waiting_for_network"]) {
		t.Retrying = "Waiting for network · " + t.Retrying
	}
	if !fallback {
		t.Retrying += " · " + count
	}
	wait, _ := jx.Float(data["wait_s"])
	t.RetryAt = time.Now().Add(time.Duration(wait * float64(time.Second)))
	if fallback {
		t.Notice(t.Retrying, "warn")
	} else if !t.Live {
		said := ""
		if d := jx.Text(data["detail"]); d != "" {
			said = ": " + d
		}
		t.Notice(fmt.Sprintf("⚠ %s%s; retrying in %.1fs (%s)", reason, said, wait, count), "warn")
	}
	if streamed {
		t.Notice("The reply was cut off; it starts again below.", "dim")
	}
}

func orStr(v any, def string) string {
	if s := jx.Text(v); s != "" && v != nil {
		return s
	}
	return def
}
