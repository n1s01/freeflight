package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
)

var projectFileNames = []string{"AGENTS.md", "CLAUDE.md"} // per directory, the first that exists

// Git run by Freeflight itself in a folder nobody has looked at yet: a repository's own .git/config can name a
// command (core.fsmonitor) that `git status` would run, so opening a folder would run code from it.
var gitArgs = []string{"-c", "core.fsmonitor=false"}

// Git runs git safely in dir with a timeout.
func Git(dir string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append(append([]string(nil), gitArgs...), args...)...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil && errb.Len() > 0 {
		return out.String(), fmt.Errorf("%s", strings.TrimSpace(errb.String()))
	}
	return out.String(), err
}

// GitRoot is the repository cwd is in, or "".
func GitRoot(cwd string) string {
	out, err := Git(cwd, 5*time.Second, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func resolve(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// ProjectKey is what a trust decision is recorded for: the repository a folder is in, or the folder itself.
func ProjectKey(cwd string) string {
	cwd = resolve(cwd)
	if root := GitRoot(cwd); root != "" {
		return root
	}
	return cwd
}

// ProjectFiles are AGENTS.md (or CLAUDE.md) from the repository root down to cwd, outermost first.
func ProjectFiles(cwd string) []string {
	cwd = resolve(cwd)
	root := GitRoot(cwd)
	if root == "" {
		root = cwd
	}
	dirs := []string{cwd}
	for p := filepath.Dir(cwd); ; p = filepath.Dir(p) {
		if p == root || strings.HasPrefix(p, root+string(filepath.Separator)) {
			dirs = append(dirs, p)
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	var found []string
	for i := len(dirs) - 1; i >= 0; i-- {
		for _, name := range projectFileNames {
			f := filepath.Join(dirs[i], name)
			if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
				found = append(found, f)
				break
			}
		}
	}
	return found
}

func osName() string {
	switch runtime.GOOS {
	case "darwin":
		out, _ := exec.Command("sw_vers", "-productVersion").Output()
		return "macOS " + strings.TrimSpace(string(out))
	case "linux":
		out, _ := exec.Command("uname", "-r").Output()
		return "Linux " + strings.TrimSpace(string(out))
	}
	return runtime.GOOS
}

func machine() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	}
	return runtime.GOARCH
}

// Environment is the <environment> part of the first message.
func Environment(cwd string) string {
	shell := filepath.Base(os.Getenv("SHELL"))
	if shell == "." || shell == "/" || shell == "" {
		shell = "sh"
	}
	lines := []string{"cwd: " + cwd, fmt.Sprintf("os: %s (%s)", osName(), machine()),
		fmt.Sprintf("shell: %s (commands run in bash -lc)", shell), "date: " + time.Now().Format("2006-01-02")}
	if root := GitRoot(cwd); root != "" {
		lines = append(lines, "git repository: "+root)
	}
	return strings.Join(lines, "\n")
}

// UserFile is the person's own instructions for every session: AGENTS.md in $FREEFLIGHT_HOME.
func UserFile() string {
	f := filepath.Join(fsx.Home(), "AGENTS.md")
	if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
		return f
	}
	return ""
}

// FrontMatter reads the `key: value` lines between the two `---` lines that open a SKILL.md; a value may be quoted,
// or run over indented lines after `>` or `|`. Nothing else of YAML is read.
func FrontMatter(text string) map[string]string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := map[string]string{}
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return out
	}
	key := ""
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			break
		}
		if key != "" && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			out[key] = strings.TrimSpace(out[key] + " " + strings.TrimSpace(line))
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "" || strings.HasPrefix(strings.TrimLeft(name, " \t"), "#") {
			continue
		}
		key, value = strings.TrimSpace(name), strings.TrimSpace(value)
		switch value {
		case ">", "|", ">-", "|-":
			out[key] = ""
		default:
			out[key] = strings.Trim(value, `"'`)
		}
	}
	return out
}

// SkillDirs are where skills are looked for: the person's own, then (in a folder they trust) the repository's and
// cwd's.
func SkillDirs(cwd string, project bool) []string {
	dirs := []string{filepath.Join(fsx.Home(), "skills")}
	if project {
		for _, base := range projectBases(cwd) {
			dirs = append(dirs, filepath.Join(base, ".agents", "skills"), filepath.Join(base, ".freeflight", "skills"))
		}
	}
	return dirs
}

func projectBases(cwd string) []string {
	cwd = resolve(cwd)
	root := GitRoot(cwd)
	if root == "" {
		root = cwd
	}
	return uniq([]string{root, cwd})
}

// Skill is a directory with a SKILL.md that opens with a name and a description.
type Skill struct {
	Name, Description, Path string
	ModelInvocation         bool // false: `disable-model-invocation: true` keeps it out of the model's context
}

// Skills: one entry per name; a later directory (the project's) replaces an earlier one (the person's).
func Skills(cwd string, project bool) []Skill {
	found := map[string]Skill{}
	var order []string
	for _, root := range SkillDirs(cwd, project) {
		matches, _ := filepath.Glob(filepath.Join(root, "*", "SKILL.md"))
		sort.Strings(matches)
		for _, f := range matches {
			raw, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			if len(raw) > 8000 {
				raw = raw[:8000]
			}
			meta := FrontMatter(strings.ToValidUTF8(string(raw), "�"))
			name := meta["name"]
			if name == "" {
				name = filepath.Base(filepath.Dir(f))
			}
			desc := clipRunes(strings.Join(strings.Fields(meta["description"]), " "), 500)
			inv := strings.ToLower(strings.TrimSpace(meta["disable-model-invocation"]))
			if _, seen := found[name]; !seen {
				order = append(order, name)
			}
			found[name] = Skill{name, desc, f, inv != "true" && inv != "yes" && inv != "1"}
		}
	}
	out := make([]Skill, 0, len(order))
	for _, n := range order {
		out = append(out, found[n])
	}
	return out
}

// MCPServers are the MCP servers the settings name.
func MCPServers(settings M) map[string]M {
	out := map[string]M{}
	for k, v := range jx.Map(settings, "mcp_servers") {
		if m, ok := v.(map[string]any); ok && (jx.Truthy(m["command"]) || jx.Truthy(m["url"])) {
			out[k] = m
		}
	}
	return out
}

// MCPNote is what a session's first message says about the servers: their names, and how bash reaches them.
func MCPNote(names []string, command string) string {
	rows := make([]string, len(names))
	for i, n := range names {
		rows[i] = "- " + n
	}
	return "<mcp_servers>\nMCP servers the person has set up, reached from bash: " +
		fmt.Sprintf("`%s tools <server>` lists a server's tools, `%s tools <server> <tool>` shows one with its "+
			"input schema, and `%s call <server> <tool> '<JSON arguments>'` calls it.\n", command, command, command) +
		strings.Join(rows, "\n") + "\n</mcp_servers>"
}

// ContextBlock is the environment and instructions sent once at the start of a session as part of the first
// message: the person's own AGENTS.md, the project's, the skills, and the MCP servers. project is false in a folder
// the person does not trust, whose AGENTS.md and skills are then left out.
func ContextBlock(cwd string, project bool) string {
	const maxChars = 40000
	parts := []string{"<environment>\n" + Environment(cwd) + "\n</environment>"}
	type file struct{ path, tag string }
	var files []file
	if mine := UserFile(); mine != "" {
		files = append(files, file{mine, "user_instructions"})
	}
	if project {
		for _, f := range ProjectFiles(cwd) {
			files = append(files, file{f, "project_instructions"})
		}
	}
	for _, f := range files {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		text := strings.ToValidUTF8(string(raw), "�")
		if r := []rune(text); len(r) > maxChars {
			text = string(r[:maxChars]) + "\n…[truncated; full file: " + f.path + "]"
		}
		parts = append(parts, fmt.Sprintf("<%s path=\"%s\">\n%s\n</%s>", f.tag, f.path, strings.TrimSpace(text), f.tag))
	}
	var rows []string
	for _, s := range Skills(cwd, project) {
		if s.ModelInvocation {
			rows = append(rows, fmt.Sprintf("- %s: %s (%s)", s.Name, s.Description, s.Path))
		}
	}
	if len(rows) > 0 {
		parts = append(parts, "<skills>\nInstructions the person keeps for particular kinds of task, one file each. "+
			"Read a file when your task matches its description.\n"+strings.Join(rows, "\n")+"\n</skills>")
	}
	servers := MCPServers(LoadSettings())
	if len(servers) > 0 {
		names := make([]string, 0, len(servers))
		for n := range servers {
			names = append(names, n)
		}
		sort.Strings(names)
		parts = append(parts, MCPNote(names, OwnCommand()+" mcp"))
	}
	return "<context>\n" + strings.Join(parts, "\n") + "\n</context>\n\n"
}

// OwnCommand is how a command the model runs reaches this Freeflight: `freeflight` when that name on PATH is this
// program, else its full path.
func OwnCommand() string {
	self, err := os.Executable()
	if err != nil {
		return "freeflight"
	}
	if found, err := exec.LookPath("freeflight"); err == nil && resolve(found) == resolve(self) {
		return "freeflight"
	}
	return shellQuote(self)
}

var safeShell = regexp.MustCompile(`^[\w@%+=:,./-]+$`)

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if safeShell.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ---- slash commands that are messages ------------------------------------------------------------------------ //

// Command is a slash command that sends text to the model: the person's own (a Markdown file each), a skill by
// name, or one that comes with Freeflight (/init, /review).
type Command struct {
	Name, Description, Kind, Path string // kind: builtin, file or skill
}

var commandName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

var builtinCommands = map[string][2]string{
	"init": {"write an AGENTS.md for this repository",
		"Look through this repository and write an AGENTS.md at its root for coding agents that work here: " +
			"how to set it up, build, lint and run the tests (the exact commands), how the code is laid out, and " +
			"the conventions and rules that matter here. Keep it short and specific to this repository. If there " +
			"is an AGENTS.md already, improve it rather than starting over.\n\n$ARGUMENTS"},
	"review": {"review the uncommitted changes",
		"Review my uncommitted changes (`git diff` and `git diff --staged`, and new files) as a careful " +
			"reviewer would: bugs, missed cases, and anything that does not do what it seems to mean, most " +
			"important first, each with the file and line. Do not change any file.\n\n$ARGUMENTS"},
}

func commandDirs(cwd string, project bool) []string {
	dirs := []string{filepath.Join(fsx.Home(), "commands")}
	if project {
		for _, base := range projectBases(cwd) {
			dirs = append(dirs, filepath.Join(base, ".freeflight", "commands"))
		}
	}
	return dirs
}

// Commands lists the message commands here; names in taken (Freeflight's own commands) keep their meaning.
func Commands(cwd string, project bool, taken []string) []Command {
	found := map[string]Command{}
	for name, b := range builtinCommands {
		found[name] = Command{name, b[0], "builtin", ""}
	}
	for _, s := range Skills(cwd, project) {
		name := strings.ToLower(s.Name)
		if commandName.MatchString(name) {
			desc := clipRunes(s.Description, 200)
			if desc == "" {
				desc = "a skill"
			}
			found[name] = Command{name, desc, "skill", s.Path}
		}
	}
	for _, root := range commandDirs(cwd, project) {
		matches, _ := filepath.Glob(filepath.Join(root, "*.md"))
		sort.Strings(matches)
		for _, f := range matches {
			name := strings.ToLower(strings.TrimSuffix(filepath.Base(f), ".md"))
			if !commandName.MatchString(name) {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			text := clipRunes(strings.ToValidUTF8(string(raw), "�"), 20000)
			about := FrontMatter(text)["description"]
			if about == "" {
				about = firstLine(text)
			}
			found[name] = Command{name, clipRunes(strings.Join(strings.Fields(about), " "), 200), "file", f}
		}
	}
	gone := map[string]bool{}
	for _, t := range taken {
		gone[strings.TrimPrefix(t, "/")] = true
	}
	var out []Command
	for name, c := range found {
		if !gone[name] {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ExpandCommand is the message a `/name words` stands for; ok is false when no such command is here.
func ExpandCommand(cwd, text string, project bool, taken []string) (string, bool) {
	head, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	if !strings.HasPrefix(head, "/") {
		return "", false
	}
	name, args := strings.ToLower(head[1:]), strings.TrimSpace(rest)
	var cmd *Command
	for _, c := range Commands(cwd, project, taken) {
		if c.Name == name {
			c := c
			cmd = &c
		}
	}
	if cmd == nil {
		return "", false
	}
	var body string
	switch cmd.Kind {
	case "builtin":
		body = builtinCommands[name][1]
	case "skill":
		body = fmt.Sprintf("Use the `%s` skill: read %s first and follow it.\n\n$ARGUMENTS", name, cmd.Path)
	default:
		raw, err := os.ReadFile(cmd.Path)
		if err != nil {
			return "", false
		}
		body = withoutFrontMatter(strings.ToValidUTF8(string(raw), "�"))
	}
	if strings.Contains(body, "$ARGUMENTS") {
		body = strings.ReplaceAll(body, "$ARGUMENTS", args)
	} else if args != "" {
		body = strings.TrimRight(body, " \t\n") + "\n\n" + args
	}
	return strings.TrimSpace(body), true
}

func withoutFrontMatter(text string) string {
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				return strings.Join(lines[i+1:], "\n")
			}
		}
	}
	return text
}

func firstLine(text string) string {
	for _, line := range strings.Split(withoutFrontMatter(text), "\n") {
		if strings.TrimSpace(line) != "" {
			return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		}
	}
	return ""
}

// ---- hooks --------------------------------------------------------------------------------------------------- //

// Human-side lifecycle hooks, configured only in ~/.freeflight/config.json (never from a repository). Each hook
// receives a JSON event on stdin. A non-zero exit from pre_bash blocks the command and returns its stderr (or
// stdout) to the model as the reason; other hooks are observational and never fail a turn.

type hookSpec struct {
	command string
	timeout time.Duration
}

func configuredHooks(event string) []hookSpec {
	raw := jx.Map(LoadSettings(), "hooks")
	entries := raw[event]
	switch e := entries.(type) {
	case string, map[string]any:
		entries = []any{e}
	}
	var out []hookSpec
	list, _ := jx.ToAny(entries).([]any)
	for _, item := range list {
		switch v := item.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				out = append(out, hookSpec{strings.TrimSpace(v), 15 * time.Second})
			}
		case map[string]any:
			cmd := strings.TrimSpace(jx.Str(v, "command"))
			if cmd == "" {
				continue
			}
			t := 15.0
			if f, ok := jx.Float(v["timeout_s"]); ok {
				t = f
			}
			if t < 1 {
				t = 1
			}
			if t > 120 {
				t = 120
			}
			out = append(out, hookSpec{cmd, time.Duration(t * float64(time.Second))})
		}
	}
	return out
}

// RunHooks runs all configured hooks for event. When blocking, the first non-zero exit returns its reason.
func RunHooks(event string, payload M, cwd string, blocking bool) string {
	specs := configuredHooks(event)
	if len(specs) == 0 {
		return ""
	}
	body := M{"event": event}
	for k, v := range payload {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	raw = append(raw, '\n')
	for _, s := range specs {
		ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
		cmd := exec.CommandContext(ctx, "sh", "-c", s.command)
		if st, err := os.Stat(cwd); err == nil && st.IsDir() {
			cmd.Dir = cwd
		}
		cmd.Stdin = bytes.NewReader(raw)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		// The hook itself is waited for; what it starts in the background keeps running after it exits.
		cmd.WaitDelay = time.Second
		err := cmd.Run()
		timedOut := ctx.Err() != nil
		cancel()
		if !blocking {
			continue
		}
		if timedOut {
			return fmt.Sprintf("hook timed out after %gs", s.timeout.Seconds())
		}
		if ee, ok := err.(*exec.ExitError); ok {
			for _, b := range []*bytes.Buffer{&stderr, &stdout} {
				if t := strings.TrimSpace(clipRunes(b.String(), 64*1024)); t != "" {
					return clipRunes(t, 1000)
				}
			}
			return fmt.Sprintf("hook exited with status %d", ee.ExitCode())
		}
		if err != nil {
			return fmt.Sprintf("hook could not run (%v)", err)
		}
	}
	return ""
}

// AttachHooks wires the person's hooks onto a, and runs on_session_start.
func AttachHooks(a *agent.Agent, sessionDir, cwd string) {
	sid := filepath.Base(sessionDir)
	a.PreBashHook = func(command string) string {
		return RunHooks("pre_bash", M{"session": sid, "cwd": cwd, "command": command}, cwd, true)
	}
	a.PostBashHook = func(command string, rc int, dur float64) {
		RunHooks("post_bash", M{"session": sid, "cwd": cwd, "command": command, "exit_code": rc,
			"duration_s": float64(int(dur*1000)) / 1000}, cwd, false)
	}
	RunHooks("on_session_start", M{"session": sid, "cwd": cwd}, cwd, false)
}
