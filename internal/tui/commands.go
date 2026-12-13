package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	osc52 "github.com/aymanbagabas/go-osc52/v2"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/mcp"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/snapshots"
	"github.com/n1s01/freeflight/internal/ui"
)

type cmdInfo struct{ name, about string }

// commandGroups are the commands as /help groups them; the `/` menu lists them in this order.
var commandGroups = []struct {
	title    string
	commands []cmdInfo
}{
	{"Conversation", []cmdInfo{
		{"/diff", "file changes since your last message (/diff all: since the first; /diff PATH: one file)"},
		{"/undo", "put the files back as they were before your last message"},
		{"/copy", "copy the model's last reply (/copy 2: the one before it; /copy code: a code block in it)"},
		{"/fork", "copy this conversation into a new session and go on there (also /branch)"},
		{"/context", "open the model's editable transcript in $EDITOR"},
		{"/thinking", "show the model's reasoning summaries (full) or leave them out"},
		{"/export", "save this session as a web page (or Markdown: /export notes.md)"},
	}},
	{"Session", []cmdInfo{
		{"/new", "start a new session in this directory"},
		{"/resume", "switch to an earlier session"},
		{"/rename", "give this session a title"},
		{"/status", "model, credentials, context and cost of this session"},
		{"/quit", "leave (Ctrl-D also works)"},
	}},
	{"Model", []cmdInfo{
		{"/model", "switch the model, at any connected provider"},
		{"/connect", "add a provider: your ChatGPT plan or an OpenCode Go key"},
		{"/effort", "reasoning effort, among those the model takes"},
		{"/usage", "this session's tokens and cost (and your ChatGPT plan's page)"},
	}},
	{"Setup", []cmdInfo{
		{"/login", "the same as /connect"},
		{"/logout", "disconnect a provider"},
		{"/mcp", "your MCP servers"},
		{"/skills", "the skills a new session here is told about"},
		{"/theme", "dark or light colours, or auto (the terminal's)"},
		{"/help", "commands and keys"},
	}},
}

// the words other coding agents use for these, so that habit does not end in "no command"; not in the menu
var aliases = map[string]string{"/exit": "/quit", "/clear": "/new", "/branch": "/fork"}

var busyOK = map[string]bool{"/help": true, "/status": true, "/usage": true, "/thinking": true, "/theme": true,
	"/skills": true, "/diff": true, "/copy": true, "/quit": true, "/mcp": true}

func commandInfo(name string) (cmdInfo, bool) {
	for _, g := range commandGroups {
		for _, c := range g.commands {
			if c.name == name {
				return c, true
			}
		}
	}
	return cmdInfo{}, false
}

var nameRe = regexp.MustCompile(`^/[a-z0-9][a-z0-9_-]*$`)

func commandName(s string) bool { return nameRe.MatchString(s) }

// CommandNames are Freeflight's own commands and their aliases: a user command cannot take these names.
func CommandNames() []string {
	var out []string
	for _, g := range commandGroups {
		for _, c := range g.commands {
			out = append(out, c.name)
		}
	}
	for a := range aliases {
		out = append(out, a)
	}
	return out
}

func (m *model) info(text string) { m.th.Info(text) }

func (m *model) saveSessionConfig(changes M) {
	path := filepath.Join(m.dir, "config.json")
	cfg := fsx.ReadObject(path)
	if cfg == nil {
		cfg = M{}
	}
	for k, v := range changes {
		cfg[k] = v
		m.a.Cfg[k] = v
	}
	_, _ = fsx.WriteJSON(path, cfg)
	m.foot = footOf(m.a)
}

func (m *model) command(name, arg string) tea.Cmd {
	switch name {
	case "/quit":
		return m.quit()
	case "/help":
		var b strings.Builder
		for _, g := range commandGroups {
			b.WriteString(m.s.Bold.Render(g.title) + "\n")
			for _, c := range g.commands {
				b.WriteString(fmt.Sprintf("  %s %s\n", m.s.Accent.Render(fmt.Sprintf("%-10s", c.name)),
					m.s.Dim.Render(c.about)))
			}
		}
		b.WriteString(m.s.Bold.Render("Keys") + "\n")
		for _, k := range [][2]string{{"enter", "send (while the model works: queued for its next step)"},
			{"alt+enter", "new line (also ctrl+j)"}, {"esc", "stop the model"},
			{"ctrl+o", "the last command's whole output (while one runs: every command of the run)"},
			{"!cmd", "run a shell command; the model sees its output with your next message (!! keeps it out)"},
			{"ctrl+c", "stop, clear the input, or twice to leave"}, {"ctrl+d", "leave"}} {
			b.WriteString(fmt.Sprintf("  %s %s\n", m.s.Accent.Render(fmt.Sprintf("%-10s", k[0])), m.s.Dim.Render(k[1])))
		}
		m.info(strings.TrimRight(b.String(), "\n"))
	case "/status":
		cfg := m.a.Cfg
		lines := []string{ui.StatusText(m.a)}
		if m.busy {
			lines = []string{m.foot.status}
		}
		lines = append(lines, fmt.Sprintf("provider %v at %v", cfg["provider"], cfg["api_base"]))
		if p := session.CredentialsProblem(cfg); p != "" {
			lines = append(lines, m.s.Err.Render(p))
		} else if session.ServiceOf(cfg) == session.ChatGPT {
			lines = append(lines, "signed in with ChatGPT · "+auth.UsageURL)
		} else {
			lines = append(lines, "credentials configured")
		}
		lines = append(lines, "session "+m.dir, "folder "+m.cwd)
		m.info(m.s.Dim.Render(strings.Join(lines, "\n")))
	case "/usage":
		meta := m.a.Meta
		text := fmt.Sprintf("%d model calls · %d tool calls · input %s (cached %s) · output %s (reasoning %s)",
			meta.ModelCalls, meta.ToolCalls, session.Kfmt(float64(meta.InputTokens)),
			session.Kfmt(float64(meta.CachedTokens)), session.Kfmt(float64(meta.OutputTokens)),
			session.Kfmt(float64(meta.ReasoningTokens)))
		if c := ui.CostText(m.a, true); c != "" {
			text += " · " + c
		}
		if meta.Auth == "chatgpt" {
			text += "\nYour ChatGPT plan's usage: " + auth.UsageURL
		}
		m.info(m.s.Dim.Render(text))
	case "/thinking":
		modes := []string{"titles", "full", "off"}
		if arg == "" {
			next := map[string]string{"titles": "full", "full": "off", "off": "titles"}
			arg = next[m.th.Thinking]
		}
		if !contains(modes, arg) {
			m.th.Notice("/thinking titles, full or off", "warn")
			return nil
		}
		m.th.Thinking = arg
		_ = session.SaveSetting("thinking", arg)
		m.info(m.s.Dim.Render("Reasoning summaries: " + arg))
	case "/theme":
		if arg == "" {
			arg = "auto"
		}
		if !contains([]string{"dark", "light", "auto"}, arg) {
			m.th.Notice("/theme dark, light or auto", "warn")
			return nil
		}
		var v any = arg
		if arg == "auto" {
			v = nil
		}
		_ = session.SaveSetting("theme", v)
		m.s = restyle(m.s, ui.Detect(v))
		m.th.S = m.s
		m.info(m.s.Dim.Render("Theme: " + arg))
	case "/skills":
		trusted := m.a.Cfg["project_instructions"] != false
		var lines []string
		for _, s := range session.Skills(m.cwd, trusted) {
			lines = append(lines, m.s.Bold.Render(s.Name)+"  "+m.s.Dim.Render(ui.Fit(s.Description, 100)))
		}
		if len(lines) == 0 {
			lines = []string{m.s.Dim.Render("No skills. A skill is a directory with a SKILL.md that opens with " +
				"`name:` and `description:`, in " + strings.Join(session.SkillDirs(m.cwd, trusted), ", "))}
		}
		m.info(strings.Join(lines, "\n"))
	case "/mcp":
		servers := session.MCPServers(session.LoadSettings())
		var lines []string
		for _, n := range sortedNames(servers) {
			lines = append(lines, m.s.Bold.Render(n)+"  "+m.s.Dim.Render(mcp.Describe(servers[n])))
		}
		if len(lines) == 0 {
			lines = []string{m.s.Dim.Render("No MCP servers. Add one with `freeflight mcp add NAME -- COMMAND` " +
				"(the model reaches them with `freeflight mcp tools` and `freeflight mcp call`).")}
		}
		m.info(strings.Join(lines, "\n"))
	case "/rename":
		if arg == "" {
			m.th.Notice("/rename TITLE", "warn")
			return nil
		}
		if err := session.SetTitle(m.dir, arg); err != nil {
			m.th.Notice(err.Error(), "err")
			return nil
		}
		m.titled = true
		m.info(m.s.Dim.Render("Renamed to " + arg))
	case "/new":
		d, err := session.Create(m.cwd, session.CreateOptions{Interactive: true})
		if err != nil {
			m.th.Notice(err.Error(), "err")
			return nil
		}
		return m.switchTo(d, false)
	case "/resume":
		list := session.ForCwd(m.cwd, true)
		var others []session.Info
		for _, in := range list {
			if in.Dir != m.dir {
				others = append(others, in)
			}
		}
		if len(others) == 0 {
			m.info(m.s.Dim.Render("No other session in this folder."))
			return nil
		}
		m.picker = newPicker("Resume a session", "", SessionRows(others), true)
		m.picker.onPick = func(i int) tea.Cmd { return m.switchTo(others[i].Dir, true) }
	case "/fork":
		d, err := session.Fork(m.dir, nil)
		if err != nil {
			m.th.Notice(err.Error(), "err")
			return nil
		}
		before := filepath.Base(m.dir)
		cmd := m.switchTo(d, true)
		m.info(m.s.Dim.Render(fmt.Sprintf("Forked %s into %s; %s is left as it was.", before, filepath.Base(d), before)))
		return cmd
	case "/model":
		return m.pickModel(arg)
	case "/effort":
		model := jx.Text(m.a.Cfg["model"])
		levels := session.ModelEfforts(m.a.Cfg, model)
		if len(levels) == 0 {
			m.info(m.s.Dim.Render("The reasoning effort of " + model + " cannot be set."))
			return nil
		}
		pick := func(level string) {
			m.saveSessionConfig(M{"reasoning_effort": level})
			_ = session.SaveSetting("reasoning_effort", level)
			m.info(m.s.Dim.Render("Reasoning effort: " + level))
		}
		if arg != "" {
			if !contains(levels, arg) {
				m.th.Notice(model+" takes the reasoning effort "+strings.Join(levels, ", ")+".", "warn")
				return nil
			}
			pick(arg)
			return nil
		}
		rows := make([][2]string, len(levels))
		for i, l := range levels {
			rows[i] = [2]string{l, ""}
			if l == jx.Text(m.a.Cfg["reasoning_effort"]) {
				rows[i][1] = "current"
			}
		}
		m.picker = newPicker("Reasoning effort of "+model, "", rows, false)
		m.picker.onPick = func(i int) tea.Cmd { pick(levels[i]); return nil }
	case "/connect", "/login":
		service := arg
		if service == "" {
			rows := [][2]string{{"ChatGPT", "sign in with your ChatGPT plan"}, {"OpenCode Go", "paste an OpenCode Go key"}}
			m.picker = newPicker("Connect a provider", "", rows, false)
			m.picker.onPick = func(i int) tea.Cmd {
				return m.selfCommand("sign-in", "login", []string{session.ChatGPT, session.OpenCode}[i])
			}
			return nil
		}
		return m.selfCommand("sign-in", "login", service)
	case "/logout":
		service := arg
		if service == "" {
			service = session.ServiceOf(m.a.Cfg)
		}
		return m.selfCommand("sign-in", "logout", service)
	case "/context":
		editor := os.Getenv("VISUAL")
		if editor == "" {
			editor = os.Getenv("EDITOR")
		}
		if editor == "" {
			editor = "vi"
		}
		parts := strings.Fields(editor)
		c := exec.Command(parts[0], append(parts[1:], filepath.Join(m.dir, "transcript.json"))...)
		return tea.ExecProcess(c, func(err error) tea.Msg { return execMsg{"the editor", err} })
	case "/export":
		path := arg
		if path == "" {
			path = filepath.Join(m.cwd, "freeflight-"+filepath.Base(m.dir)+".html")
		}
		var text string
		if low := strings.ToLower(path); strings.HasSuffix(low, ".md") || strings.HasSuffix(low, ".markdown") {
			text = session.ExportMarkdown(m.dir, 0)
		} else {
			text = session.ExportHTML(m.dir)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			m.th.Notice(err.Error(), "err")
			return nil
		}
		m.info(m.s.Dim.Render("Exported to " + path))
	case "/copy":
		return m.copyReply(arg)
	case "/diff":
		m.diff(arg)
	case "/undo":
		m.undo(arg == "force")
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func sortedNames(m map[string]M) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func restyle(old ui.Styles, p ui.Palette) ui.Styles { return ui.NewStyles(p, nil) }

// switchTo shows session d instead of the one open.
func (m *model) switchTo(d string, resumed bool) tea.Cmd {
	if err := m.open(d, resumed, nil); err != nil {
		m.th.Notice(err.Error(), "err")
		return nil
	}
	m.observe(m.program)
	return nil
}

// selfCommand runs one of Freeflight's own subcommands (a sign-in) with the terminal handed over to it.
func (m *model) selfCommand(what string, args ...string) tea.Cmd {
	exe, err := os.Executable()
	if err != nil {
		m.th.Notice(err.Error(), "err")
		return nil
	}
	return tea.ExecProcess(exec.Command(exe, args...), func(err error) tea.Msg { return execMsg{what, err} })
}

func (m *model) pickModel(arg string) tea.Cmd {
	listed, errs := session.AllModels(false)
	for svc, e := range errs {
		m.th.Notice(session.ServiceNames[svc]+": "+e, "warn")
	}
	if len(listed) == 0 {
		m.info(m.s.Dim.Render("No provider is connected: /connect adds one."))
		return nil
	}
	choose := func(mod session.Model) tea.Cmd {
		changes, err := session.SwitchModel(m.a, mod.Service, mod.ID)
		if err != nil {
			m.th.Notice(err.Error(), "err")
			return nil
		}
		m.saveSessionConfig(changes)
		_ = session.SetDefault(mod.Service, mod.ID)
		m.info(m.s.Dim.Render(fmt.Sprintf("Model: %s (%s) · effort %v", mod.ID, session.ServiceNames[mod.Service],
			jx.Text(m.a.Cfg["reasoning_effort"]))))
		return nil
	}
	if arg != "" {
		if hits := session.Search(arg, listed); len(hits) > 0 {
			return choose(listed[hits[0]])
		}
		m.th.Notice("No model matches "+arg+".", "warn")
		return nil
	}
	rows := make([][2]string, len(listed))
	current := jx.Text(m.a.Cfg["model"])
	for i, mod := range listed {
		about := session.ServiceNames[mod.Service]
		if mod.Name != "" && mod.Name != mod.ID {
			about = mod.Name + " · " + about
		}
		if mod.ID == current {
			about += " · current"
		}
		rows[i] = [2]string{mod.ID, about}
	}
	m.picker = newPicker("Switch the model", "", rows, true)
	m.picker.onPick = func(i int) tea.Cmd { return choose(listed[i]) }
	return nil
}

var codeBlock = regexp.MustCompile("(?s)```[^\n]*\n(.*?)```")

func (m *model) copyReply(arg string) tea.Cmd {
	n := 1
	code := false
	for _, w := range strings.Fields(arg) {
		if w == "code" {
			code = true
		} else if _, err := fmt.Sscan(w, &n); err != nil {
			m.th.Notice("/copy, /copy 2, /copy code", "warn")
			return nil
		}
	}
	if n < 1 || n > len(m.replies) {
		m.info(m.s.Dim.Render("No such reply to copy."))
		return nil
	}
	text := m.replies[len(m.replies)-n]
	if code {
		blocks := codeBlock.FindAllStringSubmatch(text, -1)
		if len(blocks) == 0 {
			m.info(m.s.Dim.Render("That reply has no code block."))
			return nil
		}
		text = blocks[len(blocks)-1][1]
	}
	_, _ = osc52.New(text).WriteTo(os.Stderr)
	m.info(m.s.Dim.Render(fmt.Sprintf("Copied %d characters.", len([]rune(text)))))
	return nil
}

func (m *model) diff(arg string) {
	entries := m.snaps.Entries()
	if len(entries) == 0 {
		why := "No checkpoint yet: files are snapshotted before each message."
		if m.snaps.Disabled != "" {
			why = m.snaps.Disabled
		}
		m.info(m.s.Dim.Render(why))
		return
	}
	from := entries[len(entries)-1].Commit
	path := ""
	switch arg {
	case "":
	case "all":
		from = entries[0].Commit
	default:
		path = arg
	}
	d, err := m.snaps.Diff(from, "", 200000)
	if err != nil {
		m.th.Notice(err.Error(), "err")
		return
	}
	if len(d.Files) == 0 {
		m.info(m.s.Dim.Render("No file changed."))
		return
	}
	var lines []string
	for _, f := range d.Files {
		if path != "" && f.Path != path {
			continue
		}
		counts := fmt.Sprintf("+%d -%d", f.Added, f.Deleted)
		if f.Binary {
			counts = "binary"
		}
		lines = append(lines, fmt.Sprintf("%s %s  %s", f.Status, f.Path, m.s.Dim.Render(counts)))
	}
	shown := 0
	for _, l := range strings.Split(d.Patch, "\n") {
		if path != "" {
			break
		}
		if shown == 400 {
			lines = append(lines, m.s.Dim.Render("… /diff PATH shows one file"))
			break
		}
		switch {
		case strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") || strings.HasPrefix(l, "diff ") ||
			strings.HasPrefix(l, "index "):
			continue
		case strings.HasPrefix(l, "+"):
			l = m.s.OK.Render(ui.Clean(l))
		case strings.HasPrefix(l, "-"):
			l = m.s.Err.Render(ui.Clean(l))
		case strings.HasPrefix(l, "@@"):
			l = m.s.Accent.Render(ui.Clean(l))
		default:
			l = m.s.Dim.Render(ui.Clean(l))
		}
		lines = append(lines, l)
		shown++
	}
	if path != "" {
		out, _ := exec.Command("git", "--git-dir="+m.snaps.GitDir, "--work-tree="+m.cwd, "diff", "--no-color",
			from, d.To, "--", path).Output()
		for _, l := range strings.Split(string(out), "\n") {
			switch {
			case strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++"):
				l = m.s.OK.Render(ui.Clean(l))
			case strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---"):
				l = m.s.Err.Render(ui.Clean(l))
			default:
				l = m.s.Dim.Render(ui.Clean(l))
			}
			lines = append(lines, l)
		}
	}
	m.info(strings.Join(lines, "\n"))
}

func (m *model) undo(force bool) {
	entry, changes, err := m.snaps.Undo(force)
	var conflict *snapshots.Conflict
	switch {
	case errors.As(err, &conflict):
		m.th.Notice(conflict.Error()+" /undo force puts them back anyway.", "warn")
		return
	case err != nil:
		m.th.Notice(err.Error(), "err")
		return
	case entry == nil:
		m.info(m.s.Dim.Render("Nothing to undo."))
		return
	}
	var lines []string
	for _, c := range changes {
		what := map[string]string{"A": "removed", "D": "restored", "M": "reverted"}[c.Status]
		lines = append(lines, fmt.Sprintf("%s %s", m.s.Dim.Render(what), c.Path))
	}
	if len(lines) == 0 {
		lines = []string{m.s.Dim.Render("No file had changed.")}
	}
	m.info(m.s.Bold.Render("Undid: "+ui.Fit(entry.Label, 60)) + "\n" + strings.Join(lines, "\n"))
	_ = m.a.AddUserContext("[I undid the file changes of my message \"" + ui.Fit(entry.Label, 80) +
		"\": the files are back as they were before it.]")
}

// ---- !shell -------------------------------------------------------------------------------------------------- //

// shell: `!command` runs in your shell and the model gets the output with your next message; `!!command` only
// runs.
func (m *model) shell(text string) tea.Cmd {
	share := !strings.HasPrefix(text, "!!")
	command := strings.TrimSpace(strings.TrimLeft(text, "!"))
	if command == "" {
		return nil
	}
	cwd := m.cwd
	limit := jx.Int(m.a.Cfg["tool_output_max_chars"])
	if limit <= 0 {
		limit = 40000
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		c := exec.CommandContext(ctx, "bash", "-lc", command)
		c.Dir = cwd
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		var buf bytes.Buffer
		c.Stdout, c.Stderr = &buf, &buf
		err := c.Run()
		rc := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
		} else if err != nil {
			rc, buf = 127, *bytes.NewBufferString(err.Error())
		}
		out := buf.String()
		if len(out) > limit {
			out = out[:limit/2] + fmt.Sprintf("\n… [%d characters cut] …\n", len(out)-limit) + out[len(out)-limit/2:]
		}
		return shellMsg{command: command, output: out, rc: rc, share: share}
	}
}

func (m *model) shellDone(msg shellMsg) tea.Cmd {
	m.th.CloseLine()
	m.print(m.s.Shell.Bold(true).Render(" ! ") + m.s.Shell.Render(ui.Clean(msg.command)))
	lines := strings.Split(strings.TrimRight(msg.output, "\n"), "\n")
	keep := max(m.height-12, 20)
	if len(lines) > keep {
		lines = append([]string{fmt.Sprintf("… +%d earlier lines", len(lines)-keep+1)}, lines[len(lines)-keep+1:]...)
	}
	for _, l := range lines {
		m.print("      " + m.s.Dim.Render(ui.Fit(ui.Clean(l), max(m.width-7, 20))))
	}
	if msg.rc != 0 {
		m.print("      " + m.s.Err.Render(fmt.Sprintf("exit %d", msg.rc)))
	}
	if !msg.share {
		return nil
	}
	shared := fmt.Sprintf("I ran this command myself:\n$ %s\n%s\n[exit %d]", msg.command, strings.TrimRight(msg.output,
		"\n"), msg.rc)
	later := "with your next message"
	if m.busy {
		m.a.QueueMessage(shared, nil)
		later = "at its next step"
	} else if err := m.a.AddUserContext(shared); err != nil {
		m.th.Notice("This output was not shared: "+err.Error(), "warn")
		return nil
	}
	m.info(m.s.Dim.Render("The model will see this output " + later + " (!! runs without sharing)."))
	return nil
}
