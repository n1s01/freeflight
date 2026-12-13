// Package cli is the command line: the interactive session, headless runs (-p) and the subcommands.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/charmbracelet/lipgloss"
	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/tui"
	"github.com/n1s01/freeflight/internal/ui"
	"github.com/n1s01/freeflight/internal/version"
	"golang.org/x/term"
)

type M = map[string]any

// JSONSchema is the version of the events `-p --json` prints; raised when an event changes its meaning or loses a
// field.
const JSONSchema = 1

const untrustedHeadless = "This folder is not trusted, so its AGENTS.md and project skills are left out. To load " +
	"them, run `freeflight` here once and trust the folder."

var efforts = []string{"none", "low", "medium", "high", "xhigh", "max"}

type command struct {
	about string
	run   func(args []string) int
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"login": {"connect a provider: `login` for your ChatGPT plan, `login opencode` for your OpenCode account " +
			"(`--key` to paste a key)", cmdLogin},
		"logout":   {"disconnect a provider", cmdLogout},
		"status":   {"show the sign-ins, the API keys and OpenCode Go usage and spend", cmdStatus},
		"models":   {"list and search the connected providers' models, or sync pricing", cmdModels},
		"sessions": {"list, export or delete sessions", cmdSessions},
		"trace":    {"what each model call of a session was sent and got back", cmdTrace},
		"skills":   {"list the skills a session here is told about", cmdSkills},
		"mcp":      {"MCP servers: list, add, remove; `tools` and `call` reach one from a command", cmdMCP},
		"stats":    {"token use of Freeflight sessions", cmdStats},
		"doctor":   {"offline environment and security self-check (no API calls)", cmdDoctor},
		"gc":       {"reclaim disk space under ~/.freeflight (old trash, orphan traces, snapshots)", cmdGC},
		"check":    {"live check of a provider or sign-in with a tiny agent run", cmdCheck},
		"update":   {"how to update this copy", cmdUpdate},
	}
}

func errf(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: freeflight [options] [MESSAGE]\n       freeflight COMMAND [...]")
	fmt.Fprintln(w, "\nAn agent harness that leaves the decisions to the model. Run without a command for an "+
		"interactive session in the current directory.")
	fmt.Fprintln(w, `
options:
  -p, --print TASK    run TASK without the interactive UI; activity goes to stderr, the final summary to stdout.
                      `+"`-p -`"+` reads TASK from standard input
  --json              with -p: one JSON event per line on stdout (text, tool_start, tool_end, ..., then result)
  -c, --continue      continue the most recent session in this directory (with -p: TASK is its next message)
  --resume [SESSION]  resume a session by ID (prefix), or pick one from this directory
  --fork              with --resume or -c: go on in a copy of the session, leaving it as it was
  --model MODEL       model for this session
  --effort LEVEL      reasoning effort for this session (none, low, medium, high, xhigh, max)
  --provider NAME     chatgpt (your ChatGPT plan) or opencode (OpenCode Go)
  --version           print the version

commands:`)
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-10s %s\n", n, commands[n].about)
	}
}

// global are the options before (or around) the session's first message.
type global struct {
	task                  *string
	json, cont, fork      bool
	resume                *string
	model, effort, provid string
	first                 string
}

// Main runs the command line and returns the exit code.
func Main(argv []string) int {
	if runtime.GOOS == "windows" {
		errf("Freeflight does not run natively on Windows (it requires POSIX bash). Run it inside WSL2.")
		return 2
	}
	var g global
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		value := func() (string, bool) {
			if name, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(name, "--") {
				return v, true
			}
			if i+1 < len(argv) {
				i++
				return argv[i], true
			}
			errf("%s needs a value", a)
			return "", false
		}
		name, _, _ := strings.Cut(a, "=")
		switch {
		case a == "-h" || a == "--help":
			usage(os.Stdout)
			return 0
		case a == "--version":
			fmt.Println("freeflight " + version.Version)
			return 0
		case name == "-p" || name == "--print":
			v, ok := value()
			if !ok {
				return 2
			}
			g.task = &v
		case a == "--json":
			g.json = true
		case a == "-c" || a == "--continue":
			g.cont = true
		case a == "--fork" || a == "--fork-session":
			g.fork = true
		case name == "--resume":
			v := ""
			if _, inline, ok := strings.Cut(a, "="); ok {
				v = inline
			} else if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") && commands[argv[i+1]].run == nil {
				i++
				v = argv[i]
			}
			g.resume = &v
		case name == "--model":
			v, ok := value()
			if !ok {
				return 2
			}
			g.model = v
		case name == "--effort":
			v, ok := value()
			if !ok {
				return 2
			}
			if !contains(efforts, v) {
				errf("--effort: one of %s", strings.Join(efforts, ", "))
				return 2
			}
			g.effort = v
		case name == "--provider":
			v, ok := value()
			if !ok {
				return 2
			}
			if _, known := session.ServiceNames[v]; !known {
				errf("--provider: chatgpt or opencode")
				return 2
			}
			g.provid = v
		case a == "--":
			if i+1 < len(argv) {
				g.first = strings.Join(argv[i+1:], " ")
			}
			i = len(argv)
		case strings.HasPrefix(a, "-") && a != "-":
			errf("unknown option %s (see freeflight --help)", a)
			return 2
		default:
			if c, ok := commands[a]; ok && g.first == "" {
				if _, err := session.ReadSettings(); err != nil {
					errf("%v", err)
					return 2
				}
				if wantsHelp(argv[i+1:]) {
					fmt.Printf("freeflight %s: %s\n", a, c.about)
					return 0
				}
				return c.run(argv[i+1:])
			}
			if g.first != "" {
				errf("give the first message once, in quotes: %q", strings.Join(argv[i:], " "))
				return 2
			}
			g.first = a
		}
	}
	if g.first != "" && g.task != nil {
		errf("give the task once: after -p, or as %q without -p", g.first)
		return 2
	}
	// going on would mean the defaults, and writing over the file
	if _, err := session.ReadSettings(); err != nil {
		errf("%v", err)
		return 2
	}
	cwd, _ := os.Getwd()
	overrides := M{}
	if g.model != "" {
		overrides["model"] = g.model
	}
	if g.effort != "" {
		overrides["reasoning_effort"] = g.effort
	}
	if g.provid != "" {
		overrides["service"] = g.provid
	}
	if g.effort != "" && !g.cont && g.resume == nil {
		probeOver := M{}
		for k, v := range overrides {
			if k != "reasoning_effort" {
				probeOver[k] = v
			}
		}
		probe := session.NewConfig(cwd, false, probeOver)
		offered := session.ModelEfforts(probe, jx.Text(probe["model"]))
		if !contains(offered, g.effort) {
			if len(offered) > 0 {
				errf("%v takes the reasoning effort %s.", probe["model"], strings.Join(offered, ", "))
			} else {
				errf("The reasoning effort of %v cannot be set.", probe["model"])
			}
			return 2
		}
	}
	if g.task != nil {
		return runPrint(*g.task, cwd, overrides, g.json, g.cont, g.resume)
	}
	return runInteractive(cwd, g, overrides)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ---- headless ------------------------------------------------------------------------------------------------ //

// jsonEvents prints one JSON object per line for what the agent does (`-p --json`).
type jsonEvents struct{ out io.Writer }

var streamNames = map[string]string{"response.output_text.delta": "text",
	"response.reasoning_summary_text.delta": "reasoning"}

func (j jsonEvents) emit(obj M) {
	raw, _ := fsx.Marshal(obj, -1)
	fmt.Fprintln(j.out, string(raw))
}

func (j jsonEvents) event(kind string, data M) {
	switch kind {
	case "stream":
		if name := streamNames[jx.Str(data, "event")]; name != "" {
			j.emit(M{"type": name, "delta": jx.Str(jx.Map(data, "data"), "delta")})
		}
	case "model_call":
		j.emit(M{"type": "model_call", "turn": data["turn"]})
	case "tool_start":
		j.emit(M{"type": "tool_start", "name": data["name"], "args": data["args"]})
	case "tool_end":
		j.emit(M{"type": "tool_end", "name": data["name"], "result": jx.Text(data["result"])})
	case "transcript_edit":
		out := M{"type": "context_edit"}
		for k, v := range data {
			out[k] = v
		}
		j.emit(out)
	case "retry", "transport_fallback", "compaction_start", "compaction", "compaction_failed":
		out := M{"type": kind}
		for k, v := range data {
			out[k] = v
		}
		j.emit(out)
	}
}

func usageOf(m *agent.Meta) M {
	return M{"model_calls": m.ModelCalls, "tool_calls": m.ToolCalls, "input_tokens": m.InputTokens,
		"cached_tokens": m.CachedTokens, "cache_write_tokens": m.CacheWriteTokens, "output_tokens": m.OutputTokens,
		"cost_usd": m.CostUSD}
}

// runHeadless runs a session without the interface. A new one works on its task.md; with a message an earlier one
// gets it as its next message (overrides: the model and effort for this run) and ends when the model replies.
func runHeadless(d string, asJSON bool, message *string, overrides M) (int, string) {
	a := agent.New(d)
	a.LogToStderr = false
	cfg := fsx.ReadObject(filepath.Join(d, "config.json"))
	workdir := jx.Str(cfg, "workdir")
	if workdir == "" {
		workdir, _ = os.Getwd()
	}
	session.AttachHooks(a, d, workdir)
	var js jsonEvents
	var thread *ui.Thread
	if asJSON {
		js = jsonEvents{os.Stdout}
		a.Observer = js.event
		js.emit(M{"type": "session", "schema": JSONSchema, "id": filepath.Base(d), "path": d,
			"version": version.Version, "resumed": message != nil})
	} else {
		r := lipgloss.NewRenderer(os.Stderr)
		width := 100
		if w, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && w > 0 {
			width = w
		}
		thread = ui.NewThread(ui.NewStyles(ui.Detect(session.LoadSettings()["theme"]), r), width, false,
			func(s string) { fmt.Fprintln(os.Stderr, s) })
		a.Observer = thread.Event
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		for range signals {
			a.Cancel()
		}
	}()
	var status, summary string
	var rc int
	if message == nil {
		code, err := a.Run()
		if errors.Is(err, agent.ErrCancelled) {
			a.Interrupted()
			a.Finish("interrupted", "interrupted by the user")
			return 130, ""
		}
		if err != nil {
			errf("%v", err)
			return 2, ""
		}
		rc, status, summary = code, a.Meta.Status, a.Meta.FinishSummary
	} else {
		if _, err := a.Start(); err != nil {
			errf("%v", err)
			return 2, ""
		}
		for k, v := range overrides {
			a.Cfg[k] = v
		}
		if problem := session.CredentialsProblem(a.Cfg); problem != "" {
			errf("%s", problem)
			if asJSON {
				js.emit(M{"type": "result", "status": "error", "summary": problem, "session": d})
			}
			return 2, ""
		}
		trusted := a.Cfg["project_instructions"] != false
		text := *message
		if expanded, ok := session.ExpandCommand(workdir, text, trusted, tui.CommandNames()); ok {
			text = expanded
		}
		var err error
		status, summary, err = a.Submit(text, nil)
		if errors.Is(err, agent.ErrCancelled) {
			return 130, ""
		}
		if err != nil {
			errf("%v", err)
			return 2, ""
		}
		if status == "error" || status == "stopped_usage_limit" {
			rc = 1
		}
	}
	if asJSON {
		js.emit(M{"type": "result", "status": status, "summary": summary, "session": d, "model": a.Cfg["model"],
			"usage": usageOf(a.Meta)})
		return rc, ""
	}
	thread.Settle(true)
	thread.CloseLine()
	thread.EndGroup()
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, thread.S.Dim.Render(fmt.Sprintf("%s · %s · session %s", ui.StatusText(a), status, d)))
	return rc, summary
}

// runPrint: one task, activity on stderr, the model's final reply on stdout. With cont or resume the task is the
// next message of an earlier session; `-` reads the task from standard input.
func runPrint(task, cwd string, overrides M, asJSON, cont bool, resume *string) int {
	if strings.TrimSpace(task) == "-" {
		raw, _ := io.ReadAll(os.Stdin)
		task = string(raw)
	}
	task = strings.TrimSpace(task)
	if task == "" {
		errf("No task: give it after -p, or use `-p -` and write it to standard input.")
		return 2
	}
	d := ""
	if resume != nil && *resume != "" {
		if d = session.Find(*resume); d == "" {
			errf("No single session matches %q (see `freeflight sessions --all`).", *resume)
			return 2
		}
	} else if cont || resume != nil {
		if found := session.ForCwd(cwd, false); len(found) > 0 {
			d = found[0].Dir
		} else {
			errf("No earlier session in this directory; starting a new one.")
		}
	}
	var rc int
	var summary string
	if d != "" {
		if _, ok := overrides["service"]; ok { // a session keeps the API it was started with
			errf("Ignored for a resumed session: --provider (/model moves it).")
			delete(overrides, "service")
		}
		rc, summary = runHeadless(d, asJSON, &task, overrides)
	} else {
		t := session.Trust(cwd)
		trusted := t != nil && *t
		if !trusted && (len(session.ProjectFiles(cwd)) > 0 ||
			len(session.Skills(cwd, true)) != len(session.Skills(cwd, false))) {
			// Nobody is asked here, so without this line the project's instructions would quietly be missing.
			errf("%s", untrustedHeadless)
		}
		var err error
		d, err = session.Create(cwd, session.CreateOptions{Overrides: overrides})
		if err != nil {
			errf("%v", err)
			return 2
		}
		a := agent.New(d)
		a.LoadConfig()
		if problem := session.CredentialsProblem(a.Cfg); problem != "" { // before any request: it would be a 401
			_ = os.RemoveAll(d)
			_ = os.RemoveAll(agent.TraceDir(d))
			errf("%s", problem)
			if asJSON {
				raw, _ := fsx.Marshal(M{"type": "result", "status": "error", "summary": problem}, -1)
				fmt.Println(string(raw))
			}
			return 2
		}
		// a slash command that is a message is sent as the text it stands for, as the terminal sends it
		if expanded, ok := session.ExpandCommand(cwd, task, trusted, tui.CommandNames()); ok {
			task = expanded
		}
		block := session.ContextBlock(cwd, trusted)
		if err := os.WriteFile(filepath.Join(d, "task.md"), []byte(block+task+"\n"), 0o644); err != nil {
			errf("%v", err)
			return 2
		}
		rc, summary = runHeadless(d, asJSON, nil, nil)
	}
	if summary != "" {
		// the answer is what stdout is for: `x=$(freeflight -p ...)` must not take an error for one
		if rc == 0 {
			fmt.Println(summary)
		} else {
			errf("%s", summary)
		}
	}
	return rc
}

// ---- interactive --------------------------------------------------------------------------------------------- //

func pickSession(cwd, wanted string, latest bool) string {
	if wanted != "" {
		entries, _ := os.ReadDir(session.SessionsDir())
		var matches []string
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), wanted) {
				matches = append(matches, filepath.Join(session.SessionsDir(), e.Name()))
			}
		}
		if len(matches) != 1 {
			if len(matches) == 0 {
				errf("No single session matches %q.", wanted)
			} else {
				errf("%q is ambiguous.", wanted)
			}
			return ""
		}
		return matches[0]
	}
	found := session.ForCwd(cwd, true)
	if len(found) == 0 {
		errf("No earlier session in this directory; starting a new one.")
		return ""
	}
	if latest {
		return found[0].Dir
	}
	pick, ok := tui.Select("Resume a session", "Esc starts a new session", tui.SessionRows(found))
	if !ok {
		return ""
	}
	return found[pick].Dir
}

func askTrust(cwd string) (bool, bool) {
	rows := [][2]string{{"Yes, I trust this folder", "its AGENTS.md and project skills are loaded"},
		{"No", "its AGENTS.md and project skills are left out"}}
	pick, ok := tui.Select("Do you trust the files in this folder?", session.ProjectKey(cwd)+
		"\nEither way, commands run with your permissions: Freeflight has no sandbox. Use a container for code "+
		"you do not trust.", rows)
	if !ok {
		return false, false
	}
	_ = session.SetTrust(cwd, pick == 0)
	return pick == 0, true
}

func runInteractive(cwd string, g global, overrides M) int {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		errf("The interactive session needs a terminal; use `freeflight -p \"<task>\"` for scripts.")
		return 2
	}
	d := ""
	if g.cont || g.resume != nil {
		wanted := ""
		if g.resume != nil {
			wanted = *g.resume
		}
		d = pickSession(cwd, wanted, g.cont)
	}
	resumed := d != ""
	if d != "" && g.fork { // --fork: go on in a copy; the session picked stays as it was
		before := filepath.Base(d)
		forked, err := session.Fork(d, nil)
		if err != nil {
			errf("%v", err)
			return 1
		}
		d = forked
		errf("Forked %s into %s.", before, filepath.Base(d))
	}
	if d == "" {
		if session.Trust(cwd) == nil {
			if _, ok := askTrust(cwd); !ok {
				return 0
			}
		}
		var err error
		if d, err = session.Create(cwd, session.CreateOptions{Interactive: true, Overrides: overrides}); err != nil {
			errf("%v", err)
			return 2
		}
	}
	if resumed {
		if _, ok := overrides["service"]; ok { // the transcript is in the session's provider format
			errf("Ignored for a resumed session: --provider (/model moves it).")
			delete(overrides, "service")
		}
	}
	return tui.Run(tui.Options{Dir: d, Cwd: cwd, First: g.first, Overrides: overrides, Resumed: resumed})
}

// wantsHelp: a subcommand asked for help must explain itself rather than start, since some (login) act at once.
func wantsHelp(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}
