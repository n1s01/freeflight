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
	"sort"
	"strings"
	"syscall"
	"time"

	osc52 "github.com/aymanbagabas/go-osc52/v2"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/mcp"
	"github.com/n1s01/freeflight/internal/opencode"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/snapshots"
	"github.com/n1s01/freeflight/internal/ui"
)

type cmdInfo struct{ name, about string }

// commands, in the order the `/` menu and /help list them
var commandList = []cmdInfo{
	{"/help", "Show commands and keys"},
	{"/clear", "Start a new conversation in this folder (also /new)"},
	{"/compact", "Summarize the conversation so far to free context"},
	{"/context", "Show how full the context window is"},
	{"/model", "Switch the model, at any connected provider"},
	{"/effort", "Set the reasoning effort (shift+tab cycles it)"},
	{"/resume", "Resume an earlier conversation: this folder's, or every one with /resume all (also /sessions)"},
	{"/rewind", "Put the files back as they were before your last message (also /undo)"},
	{"/diff", "File changes since your last message (/diff all, /diff PATH)"},
	{"/cost", "Tokens and cost of this session"},
	{"/usage", "Plan limits and spend: OpenCode Go allowance and budgets, or the ChatGPT usage page"},
	{"/status", "Model, provider, credentials and session"},
	{"/copy", "Copy the last reply (/copy 2: the one before; /copy code: its code block)"},
	{"/export", "Save this conversation as a web page (or Markdown: /export notes.md)"},
	{"/fork", "Copy this conversation into a new session and go on there"},
	{"/rename", "Give this session a title"},
	{"/transcript", "Open the model's editable transcript in $EDITOR"},
	{"/memory", "Edit AGENTS.md: this project's or your own"},
	{"/mcp", "Your MCP servers"},
	{"/skills", "The skills a session here is told about"},
	{"/login", "Connect a provider: your ChatGPT plan or your OpenCode account"},
	{"/logout", "Disconnect a provider"},
	{"/config", "Open ~/.freeflight/config.json in $EDITOR"},
	{"/doctor", "Check the installation (no API calls)"},
	{"/thinking", "Show reasoning summaries: titles, full or off"},
	{"/theme", "dark, light or auto"},
	{"/exit", "Leave (also /quit, ctrl+d)"},
}

// the words other tools use for these, so that habit does not end in "unknown command"; not in the menu
var aliases = map[string]string{"/quit": "/exit", "/new": "/clear", "/branch": "/fork", "/undo": "/rewind",
	"/connect": "/login", "/stats": "/cost", "/sessions": "/resume", "/continue": "/resume"}

var busyOK = map[string]bool{"/help": true, "/status": true, "/cost": true, "/usage": true, "/thinking": true,
	"/theme": true, "/skills": true, "/diff": true, "/copy": true, "/exit": true, "/mcp": true, "/context": true}

func commandInfo(name string) (cmdInfo, bool) {
	for _, c := range commandList {
		if c.name == name {
			return c, true
		}
	}
	return cmdInfo{}, false
}

var nameRe = regexp.MustCompile(`^/[a-z0-9][a-z0-9_-]*$`)

func commandName(s string) bool { return nameRe.MatchString(s) }

// CommandNames are Freeflight's own commands and their aliases: a user command cannot take these names.
func CommandNames() []string {
	var out []string
	for _, c := range commandList {
		out = append(out, c.name)
	}
	for a := range aliases {
		out = append(out, a)
	}
	return out
}

// allCommands are Freeflight's commands, then the person's, the project's and the skills.
func (m *model) allCommands() [][2]string {
	var out [][2]string
	for _, c := range commandList {
		out = append(out, [2]string{c.name, c.about})
	}
	trusted := m.a.Cfg["project_instructions"] != false
	for _, c := range session.Commands(m.cwd, trusted, CommandNames()) {
		out = append(out, [2]string{"/" + c.Name, c.Description})
	}
	return out
}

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

func editor() []string {
	e := os.Getenv("VISUAL")
	if e == "" {
		e = os.Getenv("EDITOR")
	}
	if e == "" {
		e = "vi"
	}
	return strings.Fields(e)
}

func (m *model) edit(path, what string) tea.Cmd {
	parts := editor()
	c := exec.Command(parts[0], append(parts[1:], path)...)
	return tea.ExecProcess(c, func(err error) tea.Msg { return execMsg{what, err} })
}

func (m *model) command(name, arg string) tea.Cmd {
	s := m.s
	switch name {
	case "/exit":
		return m.quit()
	case "/help":
		var b strings.Builder
		for _, c := range commandList {
			b.WriteString(s.Bold.Render(fmt.Sprintf("%-12s", c.name)) + " " + s.Dim.Render(c.about) + "\n")
		}
		b.WriteString("\n" + s.Dim.Render("Your own commands are Markdown files in ~/.freeflight/commands/ (and a "+
			"trusted project's .freeflight/commands/); skills run as /name too. ? shows the keys."))
		m.info(b.String())
	case "/status":
		cfg := m.a.Cfg
		rows := [][2]string{{"Model", fmt.Sprintf("%v · %v effort", cfg["model"], jx.Text(cfg["reasoning_effort"]))},
			{"Provider", fmt.Sprintf("%v at %v", cfg["provider"], cfg["api_base"])}}
		if p := session.CredentialsProblem(cfg); p != "" {
			rows = append(rows, [2]string{"Credentials", s.Err.Render(p)})
		} else if session.ServiceOf(cfg) == session.ChatGPT {
			rows = append(rows, [2]string{"Credentials", "signed in with ChatGPT · " + auth.UsageURL})
		} else {
			rows = append(rows, [2]string{"Credentials", "configured"})
		}
		status := m.foot.status
		if !m.busy {
			status = ui.StatusText(m.a)
		}
		rows = append(rows, [2]string{"Usage", status}, [2]string{"Session", m.dir},
			[2]string{"Folder", m.cwd})
		m.info(table(s, rows))
	case "/cost":
		meta := m.a.Meta
		rows := [][2]string{{"Model calls", fmt.Sprint(meta.ModelCalls)}, {"Tool calls", fmt.Sprint(meta.ToolCalls)},
			{"Input", fmt.Sprintf("%s tokens (%s cached)", session.Kfmt(float64(meta.InputTokens)),
				session.Kfmt(float64(meta.CachedTokens)))},
			{"Output", fmt.Sprintf("%s tokens (%s reasoning)", session.Kfmt(float64(meta.OutputTokens)),
				session.Kfmt(float64(meta.ReasoningTokens)))}}
		if c := ui.CostText(m.a, true); c != "" {
			rows = append(rows, [2]string{"Cost", c})
		}
		if meta.Auth == "chatgpt" {
			rows = append(rows, [2]string{"Plan usage", auth.UsageURL})
		}
		m.info(table(s, rows))
	case "/usage":
		if session.ServiceOf(m.a.Cfg) != session.OpenCode {
			if m.a.Meta.Auth == "chatgpt" || session.ServiceOf(m.a.Cfg) == session.ChatGPT {
				m.info(table(s, [][2]string{{"ChatGPT plan", auth.UsageURL}}))
			} else {
				m.notice("This provider reports no plan usage; /cost shows this session's.", "dim")
			}
			return nil
		}
		return func() tea.Msg {
			u, err := opencode.FetchUsage()
			if err != nil {
				return usageMsg{err: err}
			}
			return usageMsg{rows: u.Rows(time.Now())}
		}
	case "/context":
		m.info(m.contextView())
	case "/compact":
		if len(m.a.Items) < 2 {
			m.notice("Nothing to compact yet.", "dim")
			return nil
		}
		m.work = "Compacting the conversation"
		a := m.a
		return tea.Batch(tick(), func() tea.Msg {
			done, err := a.Compact()
			return compactMsg{done, err}
		})
	case "/thinking":
		modes := []string{"titles", "full", "off"}
		if arg == "" {
			arg = map[string]string{"titles": "full", "full": "off", "off": "titles"}[m.tr.thinking]
		}
		if !contains(modes, arg) {
			m.notice("/thinking titles, full or off", "warn")
			return nil
		}
		m.tr.thinking = arg
		m.redraw()
		_ = session.SaveSetting("thinking", arg)
		m.info(s.Dim.Render("Reasoning summaries: " + arg))
	case "/theme":
		if arg == "" {
			arg = "auto"
		}
		if !contains([]string{"dark", "light", "auto"}, arg) {
			m.notice("/theme dark, light or auto", "warn")
			return nil
		}
		var v any = arg
		if arg == "auto" {
			v = nil
		}
		_ = session.SaveSetting("theme", v)
		m.s = ui.NewStyles(ui.Detect(v), nil)
		m.tr.s = m.s
		m.redraw()
		m.info(m.s.Dim.Render("Theme: " + arg))
	case "/skills":
		trusted := m.a.Cfg["project_instructions"] != false
		var rows [][2]string
		for _, sk := range session.Skills(m.cwd, trusted) {
			rows = append(rows, [2]string{sk.Name, ui.Fit(sk.Description, 90)})
		}
		if len(rows) == 0 {
			m.info(s.Dim.Render("No skills. A skill is a directory with a SKILL.md that opens with `name:` and " +
				"`description:`, in " + strings.Join(session.SkillDirs(m.cwd, trusted), ", ")))
			return nil
		}
		m.info(table(s, rows))
	case "/mcp":
		servers := session.MCPServers(session.LoadSettings())
		var rows [][2]string
		for _, n := range sortedNames(servers) {
			rows = append(rows, [2]string{n, mcp.Describe(servers[n])})
		}
		if len(rows) == 0 {
			m.info(s.Dim.Render("No MCP servers. Add one with `freeflight mcp add NAME -- COMMAND`; the model " +
				"reaches them with `freeflight mcp tools` and `freeflight mcp call`."))
			return nil
		}
		m.info(table(s, rows))
	case "/rename":
		if arg == "" {
			m.notice("/rename TITLE", "warn")
			return nil
		}
		if err := session.SetTitle(m.dir, arg); err != nil {
			m.notice(err.Error(), "err")
			return nil
		}
		m.titled = true
		m.info(s.Dim.Render("Renamed to " + arg))
	case "/clear":
		d, err := session.Create(m.cwd, session.CreateOptions{Interactive: true})
		if err != nil {
			m.notice(err.Error(), "err")
			return nil
		}
		return m.switchTo(d, false)
	case "/resume":
		return m.resume(arg)
	case "/fork":
		d, err := session.Fork(m.dir, nil)
		if err != nil {
			m.notice(err.Error(), "err")
			return nil
		}
		before := filepath.Base(m.dir)
		cmd := m.switchTo(d, true)
		m.info(s.Dim.Render(fmt.Sprintf("Forked %s into %s; %s is left as it was.", before, filepath.Base(d),
			before)))
		return cmd
	case "/model":
		return m.pickModel(arg)
	case "/effort":
		return m.pickEffort(arg)
	case "/login":
		service := arg
		if service == "" {
			rows := [][2]string{{"ChatGPT", "sign in with your ChatGPT plan"},
				{"OpenCode", "sign in with your OpenCode account"},
				{"OpenCode Go key", "paste an OpenCode Go key instead"}}
			m.picker = newPicker("Connect a provider", "", rows, false)
			m.picker.onPick = func(i int) tea.Cmd {
				args := [][]string{{session.ChatGPT}, {session.OpenCode}, {session.OpenCode, "--key"}}[i]
				return m.selfCommand("sign-in", append([]string{"login"}, args...)...)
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
	case "/transcript":
		return m.edit(filepath.Join(m.dir, "transcript.json"), "the editor")
	case "/config":
		path := session.SettingsPath()
		if _, err := os.Stat(path); err != nil {
			_ = os.WriteFile(path, []byte("{}\n"), 0o600)
		}
		return m.edit(path, "config")
	case "/memory":
		project := filepath.Join(m.cwd, "AGENTS.md")
		user := filepath.Join(fsx.Home(), "AGENTS.md")
		rows := [][2]string{{"Project memory", project}, {"User memory", user + " (every session)"}}
		m.picker = newPicker("Edit memory", "", rows, false)
		m.picker.onPick = func(i int) tea.Cmd { return m.edit([]string{project, user}[i], "memory") }
	case "/doctor":
		return m.selfOutput("doctor")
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
			m.notice(err.Error(), "err")
			return nil
		}
		m.info(s.Dim.Render("Exported to " + path))
	case "/copy":
		m.copyReply(arg)
	case "/diff":
		m.diff(arg)
	case "/rewind":
		m.undo(arg == "force")
	}
	return nil
}

// table lays out rows of (label, value) with the labels in a column.
func table(s ui.Styles, rows [][2]string) string {
	width := 0
	for _, r := range rows {
		width = max(width, len([]rune(r[0])))
	}
	var out []string
	for _, r := range rows {
		out = append(out, s.Bold.Render(fmt.Sprintf("%-*s", width, r[0]))+"  "+s.Dim.Render(r[1]))
	}
	return strings.Join(out, "\n")
}

// contextView is how full the window is, as a bar of cells.
func (m *model) contextView() string {
	s := m.s
	f := m.foot
	if !m.busy {
		f = footOf(m.a)
	}
	used := m.a.Meta.LastContextTokens
	window := jx.Int(m.a.Cfg["context_window"])
	if used == 0 {
		return s.Dim.Render("No request yet: the context is measured by the first answer.")
	}
	var b strings.Builder
	if window > 0 {
		const cells = 40
		full := int(f.share*cells + 0.5)
		st := s.Accent
		if f.share >= 0.85 {
			st = s.Warn
		}
		b.WriteString(st.Render(strings.Repeat("█", full)) + s.Rule.Render(strings.Repeat("░", cells-full)) + "\n")
		b.WriteString(fmt.Sprintf("%s of %s tokens (%.0f%%) · %d items in the transcript", agent.Commas(used),
			agent.Commas(window), 100*f.share, len(m.a.Items)))
	} else {
		b.WriteString(fmt.Sprintf("%s tokens · %d items in the transcript", agent.Commas(used), len(m.a.Items)))
	}
	b.WriteString("\n" + s.Dim.Render("The model edits its own transcript to keep this down; /compact "+
		"summarizes the older part, /transcript lets you cut it yourself."))
	return b.String()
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
	sort.Strings(out)
	return out
}

// switchTo shows session d instead of the one open.
func (m *model) switchTo(d string, resumed bool) tea.Cmd {
	if err := m.open(d, resumed, nil); err != nil {
		m.notice(err.Error(), "err")
		return nil
	}
	m.clearNext = clearTerminal
	return nil
}

// selfCommand runs one of Freeflight's own subcommands (a sign-in) with the terminal handed over to it.
func (m *model) selfCommand(what string, args ...string) tea.Cmd {
	exe, err := os.Executable()
	if err != nil {
		m.notice(err.Error(), "err")
		return nil
	}
	return tea.ExecProcess(exec.Command(exe, args...), func(err error) tea.Msg { return execMsg{what, err} })
}

// selfOutput runs one of Freeflight's own subcommands and shows what it printed.
func (m *model) selfOutput(args ...string) tea.Cmd {
	return func() tea.Msg {
		exe, err := os.Executable()
		if err != nil {
			return outputMsg{args[0], err.Error()}
		}
		out, _ := exec.Command(exe, args...).CombinedOutput()
		return outputMsg{args[0], ui.Clean(string(out))}
	}
}

func (m *model) pickModel(arg string) tea.Cmd {
	listed, errs := session.AllModels(false)
	for svc, e := range errs {
		m.notice(session.ServiceNames[svc]+": "+e, "warn")
	}
	if len(listed) == 0 {
		m.info(m.s.Dim.Render("No provider is connected: /login adds one."))
		return nil
	}
	choose := func(mod session.Model) tea.Cmd {
		changes, err := session.SwitchModel(m.a, mod.Service, mod.ID)
		if err != nil {
			m.notice(err.Error(), "err")
			return nil
		}
		m.saveSessionConfig(changes)
		_ = session.SetDefault(mod.Service, mod.ID)
		m.info(m.s.Dim.Render(fmt.Sprintf("Set model to %s (%s) · %v effort", mod.ID,
			session.ServiceNames[mod.Service], jx.Text(m.a.Cfg["reasoning_effort"]))))
		return nil
	}
	if arg != "" {
		if hits := session.Search(arg, listed); len(hits) > 0 {
			return choose(listed[hits[0]])
		}
		m.notice("No model matches "+arg, "warn")
		return nil
	}
	rows := make([][2]string, len(listed))
	current := jx.Text(m.a.Cfg["model"])
	at := 0
	for i, mod := range listed {
		about := session.ServiceNames[mod.Service]
		if mod.Name != "" && mod.Name != mod.ID {
			about = mod.Name + " · " + about
		}
		if mod.ID == current {
			about += " · current"
			at = i
		}
		rows[i] = [2]string{mod.ID, about}
	}
	m.picker = newPicker("Select model", "Switching keeps the conversation.", rows, true)
	m.picker.at = at
	m.picker.onPick = func(i int) tea.Cmd { return choose(listed[i]) }
	return nil
}

func (m *model) pickEffort(arg string) tea.Cmd {
	model := jx.Text(m.a.Cfg["model"])
	levels := session.ModelEfforts(m.a.Cfg, model)
	if len(levels) == 0 {
		m.info(m.s.Dim.Render("The reasoning effort of " + model + " cannot be set."))
		return nil
	}
	pick := func(level string) {
		m.saveSessionConfig(M{"reasoning_effort": level})
		_ = session.SaveSetting("reasoning_effort", level)
		m.info(m.s.Dim.Render("Set effort to " + level))
	}
	if arg != "" {
		if !contains(levels, arg) {
			m.notice(model+" takes the reasoning effort "+strings.Join(levels, ", "), "warn")
			return nil
		}
		pick(arg)
		return nil
	}
	rows := make([][2]string, len(levels))
	at := 0
	for i, l := range levels {
		rows[i] = [2]string{effortMarks[l] + " " + l, ""}
		if l == jx.Text(m.a.Cfg["reasoning_effort"]) {
			rows[i][1], at = "current", i
		}
	}
	m.picker = newPicker("Reasoning effort of "+model, "", rows, false)
	m.picker.at = at
	m.picker.onPick = func(i int) tea.Cmd { pick(levels[i]); return nil }
	return nil
}

var codeBlock = regexp.MustCompile("(?s)```[^\n]*\n(.*?)```")

func (m *model) copyReply(arg string) {
	n := 1
	code := false
	for _, w := range strings.Fields(arg) {
		if w == "code" {
			code = true
		} else if _, err := fmt.Sscan(w, &n); err != nil {
			m.notice("/copy, /copy 2, /copy code", "warn")
			return
		}
	}
	if n < 1 || n > len(m.replies) {
		m.info(m.s.Dim.Render("No such reply to copy."))
		return
	}
	text := m.replies[len(m.replies)-n]
	if code {
		blocks := codeBlock.FindAllStringSubmatch(text, -1)
		if len(blocks) == 0 {
			m.info(m.s.Dim.Render("That reply has no code block."))
			return
		}
		text = blocks[len(blocks)-1][1]
	}
	_, _ = osc52.New(text).WriteTo(os.Stderr)
	m.info(m.s.Dim.Render(fmt.Sprintf("Copied %d characters to the clipboard.", len([]rune(text)))))
}

func (m *model) diff(arg string) {
	s := m.s
	entries := m.snaps.Entries()
	if len(entries) == 0 {
		why := "No checkpoint yet: the files are snapshotted before each message."
		if m.snaps.Disabled != "" {
			why = m.snaps.Disabled
		}
		m.info(s.Dim.Render(why))
		return
	}
	from, path := entries[len(entries)-1].Commit, ""
	switch arg {
	case "":
	case "all":
		from = entries[0].Commit
	default:
		path = arg
	}
	d, err := m.snaps.Diff(from, "", 200000)
	if err != nil {
		m.notice(err.Error(), "err")
		return
	}
	if len(d.Files) == 0 {
		m.info(s.Dim.Render("No file changed."))
		return
	}
	var lines []string
	for _, f := range d.Files {
		if path != "" && f.Path != path {
			continue
		}
		counts := s.OK.Render(fmt.Sprintf("+%d", f.Added)) + " " + s.Err.Render(fmt.Sprintf("-%d", f.Deleted))
		if f.Binary {
			counts = s.Dim.Render("binary")
		}
		lines = append(lines, s.Bold.Render(f.Status+" "+f.Path)+"  "+counts)
	}
	patch := d.Patch
	if path != "" {
		out, _ := exec.Command("git", "--git-dir="+m.snaps.GitDir, "--work-tree="+m.cwd, "diff", "--no-color",
			from, d.To, "--", path).Output()
		patch = string(out)
	}
	shown := 0
	for _, l := range strings.Split(patch, "\n") {
		if shown == 400 {
			lines = append(lines, s.Dim.Render("… /diff PATH shows one file"))
			break
		}
		switch {
		case strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") || strings.HasPrefix(l, "diff ") ||
			strings.HasPrefix(l, "index "):
			continue
		case strings.HasPrefix(l, "+"):
			l = s.OK.Render(ui.Clean(l))
		case strings.HasPrefix(l, "-"):
			l = s.Err.Render(ui.Clean(l))
		case strings.HasPrefix(l, "@@"):
			l = s.Accent.Render(ui.Clean(l))
		default:
			l = s.Dim.Render(ui.Clean(l))
		}
		lines = append(lines, l)
		shown++
	}
	m.info(strings.Join(lines, "\n"))
}

func (m *model) undo(force bool) {
	entry, changes, err := m.snaps.Undo(force)
	var conflict *snapshots.Conflict
	switch {
	case errors.As(err, &conflict):
		m.notice(conflict.Error()+" /rewind force puts them back anyway.", "warn")
		return
	case err != nil:
		m.notice(err.Error(), "err")
		return
	case entry == nil:
		m.info(m.s.Dim.Render("Nothing to rewind."))
		return
	}
	var lines []string
	for _, c := range changes {
		what := map[string]string{"A": "removed", "D": "restored", "M": "reverted"}[c.Status]
		lines = append(lines, m.s.Dim.Render(fmt.Sprintf("%-9s", what))+c.Path)
	}
	if len(lines) == 0 {
		lines = []string{m.s.Dim.Render("No file had changed.")}
	}
	m.info(m.s.Bold.Render("Rewound the files of: "+ui.Fit(entry.Label, 60)) + "\n" + strings.Join(lines, "\n"))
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
	m.tr.add(&block{kind: bShell, args: M{"command": msg.command}, result: msg.output, rc: msg.rc})
	if !msg.share {
		return nil
	}
	shared := fmt.Sprintf("I ran this command myself:\n$ %s\n%s\n[exit %d]", msg.command,
		strings.TrimRight(msg.output, "\n"), msg.rc)
	later := "with your next message"
	if m.busy {
		m.a.QueueMessage(shared, nil)
		later = "at its next step"
	} else if err := m.a.AddUserContext(shared); err != nil {
		m.notice("This output was not shared: "+err.Error(), "warn")
		return nil
	}
	m.notice("The model sees this output "+later+" (!! runs without sharing)", "dim")
	return nil
}

// resume offers the earlier conversations to go on with: this folder's, or every folder's with "all" (also when
// this folder has none). Any other word starts the list filtered by it.
func (m *model) resume(arg string) tea.Cmd {
	all := arg == "all"
	filter := ""
	if !all {
		filter = arg
	}
	others := m.otherSessions(all)
	if len(others) == 0 && !all {
		all, others = true, m.otherSessions(true)
	}
	if len(others) == 0 {
		m.info(m.s.Dim.Render("No earlier conversation yet."))
		return nil
	}
	title, sub := "Resume a conversation in this folder", "/resume all lists every folder's"
	rows := SessionRows(others)
	if all {
		title, sub = "Resume a conversation", ""
		home, _ := os.UserHomeDir()
		for i, in := range others {
			where := in.Cwd
			if home != "" && strings.HasPrefix(where, home) {
				where = "~" + where[len(home):]
			}
			rows[i][1] += " · " + where
		}
	}
	m.picker = newPicker(title, sub, rows, true)
	m.picker.filter = filter
	m.picker.refilter()
	m.picker.onPick = func(i int) tea.Cmd {
		cmd := m.switchTo(others[i].Dir, true)
		return tea.Batch(cmd, m.listFiles())
	}
	return nil
}

// otherSessions are the conversations other than the open one, the latest first.
func (m *model) otherSessions(all bool) []session.Info {
	list := session.ForCwd(m.cwd, true)
	if all {
		list = session.All()
	}
	var out []session.Info
	for _, in := range list {
		if in.Dir != m.dir {
			out = append(out, in)
		}
	}
	return out
}
