// Package tui is the interactive interface, on Bubble Tea in inline mode: what is final (the person's messages,
// replies, runs of commands, notices) is printed once into the terminal's own scrollback, where it can be scrolled,
// searched and copied as any output; only what still changes (the streamed line, the running command, the activity
// line, the input and the footer) is drawn and redrawn below it.
package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/snapshots"
	"github.com/n1s01/freeflight/internal/ui"
	"github.com/n1s01/freeflight/internal/version"
)

type M = map[string]any

// Options start the interface on a session.
type Options struct {
	Dir, Cwd  string
	First     string // the first message, sent at once
	Overrides M      // model and effort for a resumed session, without becoming defaults
	Resumed   bool
}

var frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// footer is what the footer shows, taken on the agent's own goroutine while a turn runs.
type footer struct {
	model, effort, cost string
	share               float64
	known               bool
	status              string
}

type (
	eventMsg struct {
		kind string
		data M
		foot footer
	}
	turnMsg struct {
		status, summary string
		err             error
		took            time.Duration
		commit          string
	}
	tickMsg  struct{}
	shellMsg struct {
		command, output string
		rc              int
		share           bool
	}
	titleMsg string
	execMsg  struct {
		what string
		err  error
	}
	noticeMsg struct{ text, style string }
)

type model struct {
	opts     Options
	dir      string
	cwd      string
	a        *agent.Agent
	snaps    *snapshots.Snapshots
	th       *ui.Thread
	s        ui.Styles
	in       textarea.Model
	out      []string
	width    int
	height   int
	busy     bool
	t0       time.Time
	frame    int
	foot     footer
	picker   *picker
	expanded bool
	replies  []string
	titled   bool
	quitArm  time.Time
	history  []string
	histAt   int
	prefill  string
	quitting bool
	program  *tea.Program
}

func (m *model) print(s string) { m.out = append(m.out, s) }

// flush prints what was written since the last update, in order, above the live area.
func (m *model) flush(cmds ...tea.Cmd) tea.Cmd {
	var all []tea.Cmd
	if len(m.out) > 0 {
		text := strings.Join(m.out, "\n")
		m.out = nil
		all = append(all, tea.Println(text))
	}
	for _, c := range cmds {
		if c != nil {
			all = append(all, c)
		}
	}
	switch len(all) {
	case 0:
		return nil
	case 1:
		return all[0]
	}
	return tea.Sequence(all...)
}

func newInput(s ui.Styles) textarea.Model {
	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	ta.Placeholder = "Ask anything · / for commands · ! runs a shell command"
	ta.CharLimit = 0
	ta.SetHeight(1)
	ta.MaxHeight = 10
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Placeholder = s.Dim
	ta.BlurredStyle = ta.FocusedStyle
	ta.KeyMap.InsertNewline.SetKeys("alt+enter", "ctrl+j", "shift+enter")
	ta.Focus()
	return ta
}

func footOf(a *agent.Agent) footer {
	share, known := ui.ContextShare(a)
	return footer{model: jx.Text(a.Cfg["model"]), effort: jx.Text(a.Cfg["reasoning_effort"]),
		cost: ui.CostText(a, false), share: share, known: known, status: ui.StatusText(a)}
}

// open makes d the session shown: its agent, snapshots and, when resumed, its conversation so far.
func (m *model) open(d string, resumed bool, overrides M) error {
	a := agent.New(d)
	a.LogToStderr = false
	if _, err := a.Start(); err != nil {
		return err
	}
	for k, v := range overrides {
		a.Cfg[k] = v
	}
	cwd := jx.Str(a.Cfg, "workdir")
	if cwd == "" {
		cwd = m.opts.Cwd
	}
	session.AttachHooks(a, d, cwd)
	m.dir, m.cwd, m.a = d, cwd, a
	m.snaps = snapshots.New(d, cwd)
	m.th.Thinking = jx.Str(session.LoadSettings(), "thinking")
	if m.th.Thinking == "" {
		m.th.Thinking = "titles"
	}
	m.foot = footOf(a)
	m.replies, m.titled = nil, false
	m.banner()
	if resumed {
		m.replay()
	}
	return nil
}

func (m *model) observe(p *tea.Program) {
	m.a.Observer = func(kind string, data M) {
		// The footer is read here, on the agent's goroutine, which is the only one touching its state mid-turn.
		p.Send(eventMsg{kind: kind, data: data, foot: footOf(m.a)})
	}
}

func (m *model) banner() {
	cfg := m.a.Cfg
	name := m.s.AccentBold.Render("Freeflight") + m.s.Dim.Render(" "+version.Version)
	what := fmt.Sprintf("%v · %v", cfg["model"], jx.Text(cfg["reasoning_effort"]))
	if svc := session.ServiceOf(cfg); svc != "" {
		what += " · " + session.ServiceNames[svc]
	}
	where := m.cwd
	if home, _ := os.UserHomeDir(); home != "" && strings.HasPrefix(where, home) {
		where = "~" + where[len(home):]
	}
	m.print("")
	m.print(" " + name)
	m.print(" " + m.s.Dim.Render(what))
	m.print(" " + m.s.Dim.Render(ui.Fit(where, max(m.width-2, 20))))
	if cfg["project_instructions"] == false && len(session.ProjectFiles(m.cwd)) > 0 {
		m.print(" " + m.s.Warn.Render("This folder is not trusted: its AGENTS.md and project skills are left out."))
	}
	m.print("")
}

// replay draws the end of a resumed conversation as it looked live.
func (m *model) replay() {
	entries := session.Timeline(m.dir)
	users := 0
	start := 0
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == "user" && !entries[i].Queued {
			users++
			start = i
			if users == 10 {
				break
			}
		}
	}
	if start > 0 {
		m.print(m.s.Dim.Render(fmt.Sprintf("  … %d earlier steps (/export shows the whole session)", start)))
	}
	th := m.th
	saved := th.Live
	th.Live = true
	open := false
	for _, e := range entries[start:] {
		switch e.Kind {
		case "user":
			if open && !e.Queued {
				th.CloseTurn(m.s.Dim.Render("…"))
			}
			th.User(e.Text, nil)
			open = true
		case "assistant", "finish":
			th.Reply(e.Text)
			m.replies = append(m.replies, e.Text)
		case "bash":
			r := e.Result
			if r == nil && e.Stopped {
				th.ToolStart("bash", e.Args, "")
				th.ToolEnd("bash", e.Args, ui.Stopped)
				continue
			}
			if r == nil {
				continue
			}
			tail := fmt.Sprintf("[exit %d, %.1fs]", jx.Int(r["exit_code"]), floatOf(r["duration_s"]))
			if jx.Truthy(r["killed"]) {
				tail = fmt.Sprintf("[killed after %vs timeout]", r["duration_s"])
			}
			th.ToolStart("bash", e.Args, "")
			th.ToolEnd("bash", e.Args, strings.TrimRight(session.BashOutput(e), "\n")+"\n"+tail)
		case "edit":
			th.Event("transcript_edit", e.Data)
		case "compaction", "compaction_failed":
			th.Event(e.Kind, e.Data)
		case "interrupt":
			th.Interrupted()
			open = false
		}
	}
	th.EndGroup()
	if open {
		th.CloseTurn(m.s.Dim.Render("resumed · " + ui.StatusText(m.a)))
	}
	th.Live = saved
}

func floatOf(v any) float64 {
	f, _ := jx.Float(v)
	return f
}

// ---- Bubble Tea ---------------------------------------------------------------------------------------------- //

func tick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{textarea.Blink}
	if m.opts.First != "" {
		first := m.opts.First
		cmds = append(cmds, func() tea.Msg { return submitMsg(first) })
	}
	return m.flush(cmds...)
}

type submitMsg string

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.th.Width = msg.Width
		m.in.SetWidth(max(msg.Width-4, 10))
		return m, m.flush()
	case tickMsg:
		if !m.busy {
			return m, nil
		}
		m.frame++
		return m, tick()
	case eventMsg:
		m.foot = msg.foot
		m.th.Event(msg.kind, msg.data)
		return m, m.flush()
	case turnMsg:
		return m, m.turnEnded(msg)
	case submitMsg:
		return m, m.flush(m.send(string(msg)))
	case shellMsg:
		return m, m.flush(m.shellDone(msg))
	case titleMsg:
		return m, nil
	case noticeMsg:
		m.th.Notice(msg.text, msg.style)
		return m, m.flush()
	case execMsg:
		if msg.err != nil {
			m.th.Notice(fmt.Sprintf("%s failed: %v", msg.what, msg.err), "err")
		}
		if msg.what == "the editor" {
			m.th.Info(m.s.Dim.Render("The model sees your edits with your next message."))
		}
		if msg.what == "sign-in" {
			m.foot = footOf(m.a)
		}
		return m, m.flush()
	case tea.KeyMsg:
		return m, m.key(msg)
	}
	var cmd tea.Cmd
	m.in, cmd = m.in.Update(msg)
	return m, cmd
}

func (m *model) key(msg tea.KeyMsg) tea.Cmd {
	if m.picker != nil {
		i, done := m.picker.key(msg)
		if !done {
			return nil
		}
		p := m.picker
		m.picker = nil
		if i < 0 || p.onPick == nil {
			return nil
		}
		return m.flush(p.onPick(i))
	}
	switch msg.String() {
	case "ctrl+c":
		if m.busy {
			m.a.Cancel()
			return nil
		}
		if m.in.Value() != "" {
			m.in.Reset()
			return nil
		}
		if time.Since(m.quitArm) < 2*time.Second {
			return m.quit()
		}
		m.quitArm = time.Now()
		m.th.Info(m.s.Dim.Render("Press Ctrl-C again to leave (or /quit)."))
		return m.flush()
	case "ctrl+d":
		if m.in.Value() == "" && !m.busy {
			return m.quit()
		}
	case "esc":
		if m.busy {
			m.a.Cancel()
			return nil
		}
		return nil
	case "ctrl+o":
		if m.busy && len(m.th.Group) > 0 {
			m.expanded = !m.expanded
			return nil
		}
		if m.th.LastFull != "" {
			body, _, status := ui.BashParts(m.th.LastFull)
			m.th.Info(m.s.Dim.Render(ui.Clean(strings.TrimRight(body, "\n")) + "\n" + status))
			return m.flush()
		}
		return nil
	case "enter":
		text := m.in.Value()
		if strings.TrimSpace(text) == "" {
			return nil
		}
		m.in.Reset()
		m.in.SetHeight(1)
		m.history = append(m.history, text)
		m.histAt = len(m.history)
		return m.flush(m.send(text))
	case "up":
		if m.in.Line() == 0 && len(m.history) > 0 && m.histAt > 0 {
			m.histAt--
			m.in.SetValue(m.history[m.histAt])
			return nil
		}
	case "down":
		if m.in.Line() == m.in.LineCount()-1 && m.histAt < len(m.history) {
			m.histAt++
			if m.histAt == len(m.history) {
				m.in.Reset()
			} else {
				m.in.SetValue(m.history[m.histAt])
			}
			return nil
		}
	case "tab":
		if c := m.completion(); c != "" {
			m.in.SetValue(c + " ")
			m.in.CursorEnd()
			return nil
		}
	}
	var cmd tea.Cmd
	m.in, cmd = m.in.Update(msg)
	m.in.SetHeight(min(max(m.in.LineCount(), 1), 10))
	return cmd
}

func (m *model) quit() tea.Cmd {
	m.quitting = true
	m.th.CloseLine()
	m.print(m.s.Dim.Render(fmt.Sprintf("  Resume with: freeflight --resume %s", filepath.Base(m.dir))))
	return m.flush(tea.Quit)
}

// send handles what the person typed: a command, a shell command, or a message to the model.
func (m *model) send(text string) tea.Cmd {
	stripped := strings.TrimSpace(text)
	if strings.HasPrefix(stripped, "!") {
		return m.shell(stripped)
	}
	if strings.HasPrefix(stripped, "/") {
		name := strings.Fields(stripped)[0]
		if alias, ok := aliases[name]; ok {
			stripped, name = alias+stripped[len(name):], alias
		}
		if _, ok := commandInfo(name); ok {
			m.th.Command(stripped)
			if m.busy && !busyOK[name] {
				m.in.SetValue(stripped)
				m.th.Info(m.s.Dim.Render(name + " runs once the model is done; it is back in the input " +
					"(esc stops the model)"))
				return nil
			}
			return m.command(name, strings.TrimSpace(stripped[len(name):]))
		}
		trusted := m.a.Cfg["project_instructions"] != false
		if expanded, ok := session.ExpandCommand(m.cwd, stripped, trusted, CommandNames()); ok {
			return m.message(stripped, expanded)
		}
		if commandName(name) {
			m.th.Command(stripped)
			m.th.Notice("No command "+name+" (/help lists them).", "warn")
			return nil
		}
	}
	return m.message(text, text)
}

// message sends text to the model (shown as shown): queued when a turn is under way, else a new turn.
func (m *model) message(shown, text string) tea.Cmd {
	if m.busy {
		m.a.QueueMessage(text, nil)
		return nil
	}
	if problem := session.CredentialsProblem(m.a.Cfg); problem != "" {
		m.th.User(shown, nil)
		m.th.CloseTurn(m.s.Err.Render(problem))
		return nil
	}
	m.th.User(shown, nil)
	m.busy, m.t0, m.expanded = true, time.Now(), false
	m.th.Streamed = 0
	a, snaps, t0 := m.a, m.snaps, m.t0
	label := strings.SplitN(strings.TrimSpace(shown), "\n", 2)[0]
	return tea.Batch(tick(), func() tea.Msg {
		commit := ""
		a.ToolsGate = snaps.CheckpointAsync(label, func(c string) { commit = c })
		status, summary, err := a.Submit(text, nil)
		<-a.ToolsGate
		a.ToolsGate = nil
		return turnMsg{status: status, summary: summary, err: err, took: time.Since(t0), commit: commit}
	})
}

func (m *model) turnEnded(msg turnMsg) tea.Cmd {
	m.busy = false
	m.foot = footOf(m.a)
	if msg.commit != "" {
		m.snaps.TurnEnd(msg.commit)
	}
	th := m.th
	switch {
	case errors.Is(msg.err, agent.ErrCancelled):
		th.EndGroup()
		th.Interrupted()
	case msg.err != nil:
		th.Settle(false)
		th.CloseTurn(m.s.Err.Render("error: " + msg.err.Error()))
	case msg.status == "context_full":
		th.CloseTurn(m.s.Err.Render(fmt.Sprintf("The conversation no longer fits: %s. /context opens the "+
			"transcript so you can cut it down (the model's own edits work the same way), /new starts a fresh "+
			"session, /model can switch to a model with a larger window.", msg.summary)))
	case msg.status != "replied" && msg.status != "done":
		th.CloseTurn(m.s.Err.Render(msg.status + ": " + msg.summary))
	default:
		th.Settle(true)
		th.CloseLine()
		th.EndGroup()
		m.replies = append(m.replies, msg.summary)
		th.Done(msg.took)
	}
	if m.snaps.Disabled != "" {
		th.Notice(m.snaps.Disabled, "warn")
	}
	if w := jx.Int(m.a.Cfg["context_window"]); w > 0 && msg.status != "context_full" &&
		float64(m.a.Meta.LastContextTokens) >= 0.85*float64(w) {
		th.Notice(fmt.Sprintf("The context is %.0f%% full. The model sees this too and can trim its transcript; "+
			"/context lets you do it.", 100*float64(m.a.Meta.LastContextTokens)/float64(w)), "warn")
	}
	go session.RunHooks("post_turn", M{"session": filepath.Base(m.dir), "cwd": m.cwd, "status": msg.status,
		"elapsed_s": msg.took.Seconds()}, m.cwd, false)
	var cmds []tea.Cmd
	if !m.titled && msg.err == nil && session.AutoTitles() {
		m.titled = true // one try per session opened: a failed one is not repeated
		d := m.dir
		cmds = append(cmds, func() tea.Msg { return titleMsg(session.AutoTitle(d)) })
	}
	if msg.took > 30*time.Second {
		cmds = append(cmds, tea.Printf("\a"))
	}
	return m.flush(cmds...)
}

// ---- view ---------------------------------------------------------------------------------------------------- //

func (m *model) View() string {
	if m.quitting {
		return ""
	}
	w := max(m.width, 40)
	var parts []string
	if m.busy {
		if live := m.live(w); live != "" {
			parts = append(parts, live)
		}
		parts = append(parts, m.activity(w))
		for _, q := range m.a.PendingTexts() {
			parts = append(parts, m.s.Dim.Render("   ↳ queued: "+ui.Fit(strings.ReplaceAll(q, "\n", " "), w-16)))
		}
	}
	if m.picker != nil {
		parts = append(parts, m.picker.view(m.s, w))
	} else {
		if menu := m.menu(w); menu != "" {
			parts = append(parts, menu)
		}
	}
	rule := m.s.Rule.Render(strings.Repeat("─", w))
	input := m.in.View()
	lines := strings.Split(input, "\n")
	for i := range lines {
		mark := "  "
		if i == 0 {
			mark = m.s.AccentBold.Render("› ")
		}
		lines[i] = mark + lines[i]
	}
	parts = append(parts, rule, strings.Join(lines, "\n"), rule, m.footer(w))
	return strings.Join(parts, "\n")
}

// live is what changes while the turn runs: the run of commands, the running command's last lines, the reply
// line being written.
func (m *model) live(w int) string {
	var out []string
	if g := m.th.GroupText(m.expanded); g != "" {
		if !m.expanded {
			out = append(out, g)
		} else {
			lines := strings.Split(g, "\n")
			room := max(m.height-12, 6)
			if len(lines) > room {
				lines = lines[len(lines)-room:]
			}
			out = append(out, strings.Join(lines, "\n"))
		}
	}
	if m.th.Tool != nil && !m.expanded {
		for _, line := range tailOf(m.th.ToolFile, jx.Text(m.th.Tool["command"]), 4) {
			out = append(out, m.s.Rule.Render(ui.Indent)+m.s.Dim.Render(ui.Fit(line, w-8)))
		}
	}
	if p := m.th.Partial(); strings.TrimSpace(p) != "" {
		lines := strings.Split(p, "\n")
		if len(lines) > 6 {
			lines = lines[len(lines)-6:]
		}
		for _, l := range lines {
			out = append(out, m.s.Rule.Render(ui.Pipe+"  ")+ui.Fit(ui.Clean(l), w-5))
		}
	}
	return strings.Join(out, "\n")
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

func (m *model) activity(w int) string {
	took := time.Since(m.t0)
	doing := m.th.Doing()
	if m.th.Tool != nil {
		if cmd := strings.SplitN(strings.TrimSpace(jx.Text(m.th.Tool["command"])), "\n", 2)[0]; cmd != "" {
			doing = "Running " + cmd
		}
		took = time.Since(m.th.PhaseT0)
	}
	if m.th.Phase == "compacting" {
		doing = "Compacting context"
	}
	tail := fmt.Sprintf(" · %s · esc to stop", ui.Duration(took))
	if m.th.Streamed > 0 {
		tail = fmt.Sprintf(" · %s · ↓ %s tokens · esc to stop", ui.Duration(took),
			session.Kfmt(float64(m.th.Streamed)/4))
	}
	head := m.s.Accent.Render(frames[m.frame%len(frames)]) + " "
	return head + ui.Fit(doing, max(w-xansi.StringWidth(tail)-4, 10)) + m.s.Dim.Render(tail)
}

func (m *model) footer(w int) string {
	f := m.foot
	left := fmt.Sprintf("%s · %s", f.model, f.effort)
	bar := ""
	if f.known {
		const cells = 10
		full := int(f.share*cells + 0.5)
		st := m.s.Accent
		if f.share >= 0.85 {
			st = m.s.Warn
		}
		bar = "  " + st.Render(strings.Repeat("━", full)) + m.s.Rule.Render(strings.Repeat("━", cells-full)) +
			m.s.Dim.Render(fmt.Sprintf(" %.0f%%", 100*f.share))
	}
	right := ""
	if f.cost != "" {
		right = "  " + f.cost
	}
	return m.s.Dim.Render(" "+ui.Fit(left, w/2)) + bar + m.s.Dim.Render(right)
}

// menu lists the commands that match what is typed after "/".
func (m *model) menu(w int) string {
	v := m.in.Value()
	if !strings.HasPrefix(v, "/") || strings.ContainsAny(v, " \n") {
		return ""
	}
	var rows []string
	for _, c := range m.allCommands() {
		if strings.HasPrefix(c[0], v) {
			rows = append(rows, "  "+m.s.Accent.Render(fmt.Sprintf("%-12s", c[0]))+" "+
				m.s.Dim.Render(ui.Fit(c[1], max(w-17, 10))))
		}
		if len(rows) == 8 {
			break
		}
	}
	return strings.Join(rows, "\n")
}

func (m *model) completion() string {
	v := m.in.Value()
	if !strings.HasPrefix(v, "/") || strings.ContainsAny(v, " \n") {
		return ""
	}
	for _, c := range m.allCommands() {
		if strings.HasPrefix(c[0], v) {
			return c[0]
		}
	}
	return ""
}

// allCommands are Freeflight's commands, then the person's, the project's and the skills.
func (m *model) allCommands() [][2]string {
	var out [][2]string
	for _, g := range commandGroups {
		for _, c := range g.commands {
			out = append(out, [2]string{c.name, c.about})
		}
	}
	trusted := m.a.Cfg["project_instructions"] != false
	for _, c := range session.Commands(m.cwd, trusted, CommandNames()) {
		out = append(out, [2]string{"/" + c.Name, c.Description})
	}
	return out
}

// Run starts the interface on a session and returns the exit code.
func Run(o Options) int {
	settings := session.LoadSettings()
	r := lipgloss.NewRenderer(os.Stdout)
	s := ui.NewStyles(ui.Detect(settings["theme"]), r)
	m := &model{opts: o, s: s, width: 80}
	m.th = ui.NewThread(s, 80, true, m.print)
	m.in = newInput(s)
	if err := m.open(o.Dir, o.Resumed, o.Overrides); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	p := tea.NewProgram(m, tea.WithOutput(os.Stdout))
	m.program = p
	m.observe(p)
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if m.busy {
		m.a.Cancel()
	}
	return 0
}
