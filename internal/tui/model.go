// Package tui is the interactive interface, on Bubble Tea, drawn inline: finished blocks of the conversation go to
// the terminal's scrollback (scrollback.go), and under them the live part is redrawn: what is still changing, the
// status line, the input between two rules and the footer.
package tui

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// footer is what the footer shows, taken on the agent's own goroutine while a turn runs.
type footer struct {
	model, effort, cost, service string
	share                        float64
	known                        bool
	status                       string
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
	tickMsg   struct{}
	resizeMsg int
	shellMsg  struct {
		command, output string
		rc              int
		share           bool
	}
	titleMsg   string
	filesMsg   []string
	compactMsg struct {
		done bool
		err  error
	}
	execMsg struct {
		what string
		err  error
	}
	outputMsg struct{ what, text string }
	usageMsg  struct {
		rows [][2]string
		err  error
	}
	submitMsg string
)

type model struct {
	opts    Options
	dir     string
	cwd     string
	a       *agent.Agent
	snaps   *snapshots.Snapshots
	tr      *transcript
	act     activity
	s       ui.Styles
	in      textarea.Model
	program *tea.Program

	width, height int
	full          bool // fullscreen (fullscreen.go); else inline (scrollback.go)
	scroll        int  // fullscreen: lines up from the bottom; 0 follows the conversation
	seen          int  // fullscreen: lines the conversation had when it was last drawn
	pane          pane
	sel           selection
	flash         string // a short word in the footer: "Copied 12 characters"
	earlier       int    // other conversations in this folder, for the banner's hint
	resumed       bool
	flashAt       time.Time
	pr            *printer
	sized         bool   // the terminal's size is known, so blocks can be printed at its width
	clearNext     string // what to clear the terminal with before the next print: clearTerminal or clearScreen
	rows          int    // terminal rows printed since it was cleared, while that is less than a screen
	resizes       int    // the last resize, so that only the last of a burst redraws
	busy          bool
	t0            time.Time
	foot          footer
	picker        *picker
	replies       []string
	titled        bool
	quitArm       time.Time
	history       []string
	histAt        int
	quitting      bool
	help          bool // the shortcuts, under the input
	menuAt        int
	menuShut      string // the input the menu was closed for (Esc)
	files         []string
	work          string // something other than a turn under way: compacting
}

func newInput(s ui.Styles) textarea.Model {
	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	ta.Placeholder = "Try \"fix the failing test\" · / for commands · ! for bash · @ for files"
	ta.CharLimit = 0
	ta.SetHeight(1)
	ta.MaxHeight = 12
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Placeholder = s.Dim
	ta.FocusedStyle.Base = lipgloss.NewStyle()
	ta.BlurredStyle = ta.FocusedStyle
	ta.KeyMap.InsertNewline.SetKeys("alt+enter", "ctrl+j", "shift+enter")
	ta.Focus()
	return ta
}

func footOf(a *agent.Agent) footer {
	share, known := ui.ContextShare(a)
	svc := session.ServiceNames[session.ServiceOf(a.Cfg)]
	return footer{model: jx.Text(a.Cfg["model"]), effort: jx.Text(a.Cfg["reasoning_effort"]),
		cost: ui.CostText(a, false), share: share, known: known, status: ui.StatusText(a), service: svc}
}

func (m *model) info(text string) {
	m.tr.add(&block{kind: bInfo, text: text})
}

func (m *model) notice(text, style string) {
	m.tr.add(&block{kind: bNotice, text: text, style: style})
}

func (m *model) echo(text string) {
	m.tr.add(&block{kind: bUser, text: text})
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
	m.dir, m.cwd, m.a, m.resumed = d, cwd, a, resumed
	m.earlier = len(m.otherSessions(false))
	m.snaps = snapshots.New(d, cwd)
	thinking := jx.Str(session.LoadSettings(), "thinking")
	if thinking == "" {
		thinking = "titles"
	}
	m.tr = &transcript{s: m.s, thinking: thinking}
	m.foot = footOf(a)
	m.replies, m.titled = nil, false
	m.tr.add(&block{kind: bBanner, text: m.bannerText()})
	if resumed {
		m.replay()
	}
	if m.program != nil {
		m.observe(m.program)
	}
	return nil
}

func (m *model) observe(p *tea.Program) {
	a := m.a
	a.Observer = func(kind string, data M) {
		if kind == "log" {
			return
		}
		// The footer is read here, on the agent's goroutine, the only one touching its state mid-turn.
		p.Send(eventMsg{kind: kind, data: data, foot: footOf(a)})
	}
}

func (m *model) bannerText() string {
	cfg := m.a.Cfg
	what := fmt.Sprintf("%v with %v effort", cfg["model"], jx.Text(cfg["reasoning_effort"]))
	if svc := session.ServiceOf(cfg); svc != "" {
		what += " · " + session.ServiceNames[svc]
	}
	where := m.cwd
	if home, _ := os.UserHomeDir(); home != "" && strings.HasPrefix(where, home) {
		where = "~" + where[len(home):]
	}
	lines := []string{m.s.Dim.Render(what), m.s.Dim.Render(where)}
	if cfg["project_instructions"] == false && len(session.ProjectFiles(m.cwd)) > 0 {
		lines = append(lines, m.s.Warn.Render("⚠ Not trusted: AGENTS.md and project skills are left out"))
	}
	if n := m.earlier; n > 0 && !m.resumed {
		word := "conversations"
		if n == 1 {
			word = "conversation"
		}
		lines = append(lines, "", m.s.Dim.Render(fmt.Sprintf("%d earlier %s here · ", n, word))+
			m.s.Accent.Render("/resume")+m.s.Dim.Render(" to go on with one"))
	}
	return banner(m.s, version.Version, lines, max(m.width, 40))
}

// replay draws the end of a resumed conversation as it looked live.
func (m *model) replay() {
	entries := session.Timeline(m.dir)
	users, start := 0, 0
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == "user" && !entries[i].Queued {
			users++
			start = i
			if users == 20 {
				break
			}
		}
	}
	if start > 0 {
		m.notice(fmt.Sprintf("%d earlier steps are not shown (/export has the whole session)", start), "dim")
	}
	for _, e := range entries[start:] {
		switch e.Kind {
		case "user":
			m.tr.add(&block{kind: bUser, text: e.Text})
		case "assistant", "finish":
			m.tr.add(&block{kind: bText, text: e.Text})
			m.replies = append(m.replies, e.Text)
		case "reasoning":
			m.tr.add(&block{kind: bThinking, text: e.Text})
		case "bash":
			b := &block{kind: bTool, name: "bash", args: e.Args, done: true}
			switch r := e.Result; {
			case r == nil && e.Stopped:
				b.result = ui.Stopped
			case r == nil:
				continue
			case jx.Truthy(r["killed"]):
				b.result = strings.TrimRight(session.BashOutput(e), "\n") +
					fmt.Sprintf("\n[killed after %vs timeout]", r["duration_s"])
			default:
				d, _ := jx.Float(r["duration_s"])
				b.result = strings.TrimRight(session.BashOutput(e), "\n") +
					fmt.Sprintf("\n[exit %d, %.1fs]", jx.Int(r["exit_code"]), d)
			}
			m.tr.add(b)
		case "edit":
			m.tr.event(&m.act, "transcript_edit", e.Data)
		case "compaction", "compaction_failed":
			m.tr.event(&m.act, e.Kind, e.Data)
		case "interrupt":
			m.notice("Interrupted", "err")
		}
	}
	m.act = activity{}
}

// ---- Bubble Tea ---------------------------------------------------------------------------------------------- //

func tick() tea.Cmd {
	return tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{textarea.Blink, m.listFiles()}
	if m.opts.First != "" {
		first := m.opts.First
		cmds = append(cmds, func() tea.Msg { return submitMsg(first) })
	}
	return tea.Batch(cmds...)
}

func (m *model) listFiles() tea.Cmd {
	cwd := m.cwd
	return func() tea.Msg {
		out, err := exec.Command("git", "-C", cwd, "-c", "core.fsmonitor=false", "ls-files", "-co",
			"--exclude-standard").Output()
		var files []string
		if err == nil {
			files = strings.Split(strings.TrimSpace(string(out)), "\n")
		} else {
			_ = filepath.WalkDir(cwd, func(p string, d os.DirEntry, err error) error {
				if err != nil || len(files) > 5000 {
					return filepath.SkipDir
				}
				name := d.Name()
				if d.IsDir() && p != cwd && (strings.HasPrefix(name, ".") || name == "node_modules") {
					return filepath.SkipDir
				}
				if !d.IsDir() {
					rel, _ := filepath.Rel(cwd, p)
					files = append(files, rel)
				}
				return nil
			})
		}
		if len(files) > 20000 {
			files = files[:20000]
		}
		return filesMsg(files)
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	m.commit()
	return m, cmd
}

func (m *model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		widthChanged := m.sized && msg.Width != m.width
		m.width, m.height, m.sized = msg.Width, msg.Height, true
		m.in.SetWidth(max(msg.Width-4, 10))
		if len(m.tr.blocks) > 0 && m.tr.blocks[0].kind == bBanner && m.tr.flushed == 0 {
			m.tr.blocks[0].text, m.tr.blocks[0].dirty = m.bannerText(), true
		}
		if !widthChanged {
			return nil
		}
		// what is in the scrollback was wrapped for the old width: print it again once the resizing stops
		m.resizes++
		n := m.resizes
		return tea.Tick(200*time.Millisecond, func(time.Time) tea.Msg { return resizeMsg(n) })
	case resizeMsg:
		if int(msg) == m.resizes {
			m.redraw()
		}
		return nil
	case tickMsg:
		if !m.busy && m.work == "" {
			return nil
		}
		m.tr.frame++
		return tick()
	case eventMsg:
		m.foot = msg.foot
		m.tr.event(&m.act, msg.kind, msg.data)
		return nil
	case turnMsg:
		return m.turnEnded(msg)
	case submitMsg:
		return m.send(string(msg))
	case shellMsg:
		return m.shellDone(msg)
	case filesMsg:
		m.files = msg
		return nil
	case titleMsg:
		return nil
	case compactMsg:
		m.work = ""
		m.foot = footOf(m.a)
		if msg.err != nil {
			m.notice("Compaction failed: "+msg.err.Error(), "err")
		} else if !msg.done {
			m.notice("Nothing was compacted.", "dim")
		}
		return nil
	case outputMsg:
		m.info(m.s.Dim.Render(strings.TrimRight(msg.text, "\n")))
		return nil
	case usageMsg:
		if msg.err != nil {
			m.notice("Usage is unavailable: "+msg.err.Error(), "err")
		} else {
			m.info(table(m.s, msg.rows))
		}
		return nil
	case execMsg:
		if msg.err != nil {
			m.notice(fmt.Sprintf("%s failed: %v", msg.what, msg.err), "err")
		}
		switch msg.what {
		case "the editor":
			m.info(m.s.Dim.Render("Saved. The model sees the edited transcript with your next message."))
		case "sign-in":
			m.foot = footOf(m.a)
		}
		return nil
	case flashMsg:
		return nil
	case tea.MouseMsg:
		if m.full {
			return m.mouse(msg)
		}
		return nil
	case tea.KeyMsg:
		return m.key(msg)
	}
	var cmd tea.Cmd
	m.in, cmd = m.in.Update(msg)
	return cmd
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
		return p.onPick(i)
	}
	items := m.menuItems()
	key := msg.String()
	if key != "ctrl+c" {
		m.quitArm = time.Time{}
	}
	switch key {
	case "ctrl+c":
		switch {
		case m.busy:
			m.a.Cancel()
		case m.in.Value() != "":
			m.in.Reset()
			m.resize()
		case time.Since(m.quitArm) < 2*time.Second:
			return m.quit()
		default:
			m.quitArm = time.Now()
		}
		return nil
	case "ctrl+d":
		if m.in.Value() == "" && !m.busy {
			return m.quit()
		}
	case "esc":
		switch {
		case len(items) > 0:
			m.menuShut = m.in.Value()
		case m.help:
			m.help = false
		case m.busy:
			m.a.Cancel()
		case m.scroll > 0:
			m.scroll = 0
		case m.in.Value() != "":
			m.in.Reset()
			m.resize()
		}
		return nil
	case "ctrl+o":
		m.tr.expanded = !m.tr.expanded
		m.redraw()
		return nil
	case "ctrl+l":
		m.redraw()
		if m.full {
			return tea.ClearScreen
		}
		return nil
	case "pgup", "shift+up":
		if m.full {
			m.scrollBy(max(m.height/2, 3))
			return nil
		}
	case "pgdown", "shift+down":
		if m.full {
			m.scrollBy(-max(m.height/2, 3))
			return nil
		}
	case "shift+tab":
		m.cycleEffort()
		return nil
	case "?":
		if m.in.Value() == "" {
			m.help = !m.help
			return nil
		}
	case "tab":
		if len(items) > 0 {
			m.applyMenu(items[min(m.menuAt, len(items)-1)])
			return nil
		}
		return nil
	case "up", "ctrl+p":
		if len(items) > 0 {
			m.menuAt = (m.menuAt + len(items) - 1) % len(items)
			return nil
		}
		if m.in.Line() == 0 && m.histAt > 0 {
			m.histAt--
			m.in.SetValue(m.history[m.histAt])
			m.resize()
			return nil
		}
	case "down", "ctrl+n":
		if len(items) > 0 {
			m.menuAt = (m.menuAt + 1) % len(items)
			return nil
		}
		if m.in.Line() == m.in.LineCount()-1 && m.histAt < len(m.history) {
			m.histAt++
			if m.histAt == len(m.history) {
				m.in.Reset()
			} else {
				m.in.SetValue(m.history[m.histAt])
			}
			m.resize()
			return nil
		}
	case "enter":
		if len(items) > 0 {
			it := items[min(m.menuAt, len(items)-1)]
			if it.kind == "command" {
				m.in.SetValue(it.value)
			} else {
				m.applyMenu(it)
				return nil
			}
		}
		text := m.in.Value()
		// a line ending in \ goes on to the next one, as in a shell
		if strings.HasSuffix(text, "\\") && m.in.Line() == m.in.LineCount()-1 {
			m.in.SetValue(strings.TrimSuffix(text, "\\") + "\n")
			m.resize()
			return nil
		}
		if strings.TrimSpace(text) == "" {
			return nil
		}
		m.in.Reset()
		m.resize()
		m.help, m.menuAt, m.scroll = false, 0, 0
		if len(m.history) == 0 || m.history[len(m.history)-1] != text {
			m.history = append(m.history, text)
		}
		m.histAt = len(m.history)
		return m.send(text)
	}
	before := m.in.Value()
	var cmd tea.Cmd
	m.in, cmd = m.in.Update(msg)
	if m.in.Value() != before {
		m.menuAt, m.help = 0, false
	}
	m.resize()
	return cmd
}

func (m *model) resize() {
	rows := 0
	w := max(m.width-4, 10)
	for _, l := range strings.Split(m.in.Value(), "\n") {
		rows += max(1, (xansi.StringWidth(l)+w-1)/w)
	}
	m.in.SetHeight(min(max(rows, 1), 12))
}

var effortMarks = map[string]string{"none": "○", "minimal": "○", "low": "◔", "medium": "◑", "high": "◕",
	"xhigh": "●", "max": "●"}

// cycleEffort moves to the next reasoning effort the model takes (shift+tab).
func (m *model) cycleEffort() {
	if m.busy {
		return
	}
	levels := session.ModelEfforts(m.a.Cfg, jx.Text(m.a.Cfg["model"]))
	if len(levels) == 0 {
		return
	}
	at := 0
	for i, l := range levels {
		if l == jx.Text(m.a.Cfg["reasoning_effort"]) {
			at = i + 1
		}
	}
	m.saveSessionConfig(M{"reasoning_effort": levels[at%len(levels)]})
}

// quit prints what is left of the conversation and then ends the program, in that order, through the printer.
func (m *model) quit() tea.Cmd {
	if m.full {
		m.quitting = true
		return tea.Quit
	}
	if m.sized {
		if out := m.take(true); len(out) > 0 || m.clearNext != "" {
			m.commitText(out)
		}
	}
	m.quitting = true
	if m.pr.p == nil {
		return tea.Quit
	}
	m.pr.push(printItem{quit: true})
	return nil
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
			m.echo(stripped)
			if (m.busy || m.work != "") && !busyOK[name] {
				m.in.SetValue(stripped)
				m.notice(name+" runs once the model is done; it is back in the input (esc stops the model)", "dim")
				return nil
			}
			return m.command(name, strings.TrimSpace(stripped[len(name):]))
		}
		trusted := m.a.Cfg["project_instructions"] != false
		if expanded, ok := session.ExpandCommand(m.cwd, stripped, trusted, CommandNames()); ok {
			return m.message(stripped, expanded)
		}
		if commandName(name) {
			m.echo(stripped)
			m.notice("Unknown command "+name+" (/help lists them)", "warn")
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
	if m.work != "" {
		m.in.SetValue(text)
		m.notice("Wait until "+m.work+" is done; the message is back in the input", "dim")
		return nil
	}
	m.echo(shown)
	if problem := session.CredentialsProblem(m.a.Cfg); problem != "" {
		m.notice(problem+" (/login connects a provider)", "err")
		return nil
	}
	m.busy, m.t0 = true, time.Now()
	m.act = activity{phase: "thinking", since: time.Now()}
	a, snaps, t0 := m.a, m.snaps, m.t0
	label := strings.SplitN(strings.TrimSpace(shown), "\n", 2)[0]
	return tea.Batch(tick(), func() tea.Msg {
		commit := ""
		gate := snaps.CheckpointAsync(label, func(c string) { commit = c })
		a.ToolsGate = gate
		status, summary, err := a.Submit(text, nil)
		<-gate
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
	m.tr.closeOpen()
	switch {
	case errors.Is(msg.err, agent.ErrCancelled):
		m.tr.stopTools()
		m.notice("Interrupted · What should Freeflight do instead?", "err")
	case msg.err != nil:
		m.tr.stopTools()
		m.notice("Error: "+msg.err.Error(), "err")
	case msg.status == "context_full":
		m.notice(fmt.Sprintf("The conversation no longer fits: %s. /compact summarizes it, /transcript lets you "+
			"cut it down, /clear starts a fresh session, /model can switch to a model with a larger window.",
			msg.summary), "err")
	case msg.status != "replied" && msg.status != "done":
		m.notice(msg.status+": "+msg.summary, "err")
	default:
		m.replies = append(m.replies, msg.summary)
		if msg.took >= 10*time.Second {
			m.tr.add(&block{kind: bDone, text: "Worked for " + ui.Duration(msg.took)})
		}
	}
	if m.snaps.Disabled != "" {
		m.notice(m.snaps.Disabled, "warn")
	}
	if w := jx.Int(m.a.Cfg["context_window"]); w > 0 && msg.status != "context_full" &&
		float64(m.a.Meta.LastContextTokens) >= 0.85*float64(w) {
		m.notice(fmt.Sprintf("Context is %.0f%% full. The model sees this too and can trim its transcript; "+
			"/compact summarizes it.", 100*float64(m.a.Meta.LastContextTokens)/float64(w)), "warn")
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
		cmds = append(cmds, func() tea.Msg { fmt.Fprint(os.Stderr, "\a"); return nil })
	}
	return tea.Batch(cmds...)
}

// Run starts the interface on a session and returns the exit code.
func Run(o Options) int {
	settings := session.LoadSettings()
	s := ui.NewStyles(ui.Detect(settings["theme"]), lipgloss.NewRenderer(os.Stdout))
	m := &model{opts: o, s: s, width: 100, height: 30, pr: newPrinter(), full: settings["screen"] != "inline"}
	if !m.full {
		// starting on a clear screen puts the banner at the top and the input at the bottom; the scrollback stays
		m.clearNext = clearScreen
	}
	m.in = newInput(s)
	if err := m.open(o.Dir, o.Resumed, o.Overrides); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	opts := []tea.ProgramOption{tea.WithOutput(os.Stdout)}
	if m.full {
		opts = append(opts, tea.WithAltScreen(), tea.WithMouseCellMotion())
	}
	p := tea.NewProgram(m, opts...)
	m.program, m.pr.p = p, p
	m.observe(p)
	done := make(chan struct{})
	go m.pr.run(done)
	_, err := p.Run()
	close(done)
	m.pr.leftover()
	if m.busy {
		m.a.Cancel()
	}
	if m.full {
		// the screen is gone: the conversation goes to the scrollback, where the terminal keeps it
		m.tr.expanded = false
		fmt.Println(strings.Join(m.tr.lines(max(m.width, 40)), "\n"))
	}
	fmt.Println(m.s.Dim.Render("\nResume this session with: freeflight --resume " + filepath.Base(m.dir)))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
