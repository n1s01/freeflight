package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/assets"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
)

// InteractiveNote is appended to the system prompt in interactive sessions only; headless runs use prompt.md as it
// is.
const InteractiveNote = "\nThis is an interactive session with a person. A reply without a tool call ends your turn " +
	"and is shown to them; their next message continues the session.\n"

const trashedAt = ".trashed-at"

var userSettings = []string{"model", "reasoning_effort", "api_base", "auth", "api_key_env", "bash_timeout_s",
	"request_extra", "shell_environment_policy", "retry_budget_s", "request_max_retries", "stream_max_retries",
	"unbounded_connection_retries", "stream_idle_timeout_ms", "compaction", "progress_updates", "next_question",
	"send_reasoning", "context_window", "max_output_tokens", "model_options", "service_tier"}
var providerSettings = map[string]bool{"model": true, "api_base": true, "auth": true, "api_key_env": true,
	"request_extra": true, "context_window": true, "max_output_tokens": true, "model_options": true,
	"service_tier": true}

var defaultModels = map[string]any{agent.Responses: ChatGPTModel, agent.Anthropic: "claude-opus-5-5",
	agent.Chat: nil}

// NewConfig is the config.json a session started in cwd now would get: the settings, the provider's route, the
// overrides. overrides["service"] picks the provider; an address set by hand is used as it is.
func NewConfig(cwd string, interactive bool, overrides M) M {
	settings := LoadSettings()
	overrides = jx.Copy(overrides)
	picked := jx.Str(overrides, "service")
	delete(overrides, "service")
	_, oBase := overrides["api_base"]
	_, oProv := overrides["provider"]
	_, sBase := settings["api_base"]
	_, sProv := settings["provider"]
	byHand := picked == "" && (oBase || oProv || (jx.Str(settings, "service") == "" && (sBase || sProv)))
	service := ""
	if !byHand {
		service = picked
		if service == "" {
			service = jx.Str(settings, "service")
		}
		if service == "" {
			if c := Connected(); len(c) > 0 {
				service = c[0]
			} else {
				service = ChatGPT
			}
		}
	}
	name := jx.Str(overrides, "provider")
	if name == "" {
		name = jx.Str(settings, "provider")
	}
	if name == "" {
		name = agent.Responses
	}
	config := M{"provider": name, "model": defaultModels[name],
		"reasoning_effort": agent.DefaultConfig()["reasoning_effort"],
		"workdir":          cwd, "auth": "auto", "api_key_env": nil, "retry_budget_s": nil}
	if p, err := agent.GetProvider(name); err == nil && p.DefaultBase() != "" {
		config["api_base"] = p.DefaultBase()
	}
	settingsProvider := jx.Str(settings, "provider")
	if settingsProvider == "" {
		settingsProvider = agent.Responses
	}
	moved := oProv && jx.Str(overrides, "provider") != "" && jx.Str(overrides, "provider") != settingsProvider
	for _, k := range userSettings { // another API than the settings describe: not its model
		if v, ok := settings[k]; ok && !(moved && providerSettings[k]) {
			config[k] = v
		}
	}
	if service != "" {
		_, hadModel := config["model"]
		if picked != "" && picked != jx.Str(settings, "service") {
			delete(config, "model") // the saved model belongs to another provider
			hadModel = false
		}
		model := jx.Str(overrides, "model")
		if model == "" && hadModel {
			model = jx.Str(settings, "model")
		}
		if model == "" {
			model = DefaultModel(service)
		}
		config["model"] = model
		route, _ := Route(service, model)
		for k, v := range route {
			config[k] = v
		}
	}
	if interactive {
		config["max_turns"], config["reasoning_summary"] = nil, "auto" // the person can interrupt any time
		// Someone is watching: tell them what is happening unless they said no. Headless runs keep it off.
		if _, ok := config["progress_updates"]; !ok {
			config["progress_updates"] = true
		}
	}
	defaults := M{}
	for _, k := range []string{"reasoning_effort", "context_window", "max_output_tokens", "request_extra",
		"service_tier"} {
		if v, ok := overrides[k]; ok {
			defaults[k] = v
		} else {
			defaults[k] = config[k]
		}
	}
	config["model_defaults"] = defaults
	model := jx.Str(overrides, "model")
	if model == "" {
		model = jx.Str(config, "model")
	}
	for k, v := range ModelChanges(config, model) {
		config[k] = v
	}
	for k, v := range overrides {
		config[k] = v
	}
	if _, ok := config["context_window"]; !ok {
		config["context_window"] = nil
		if m := jx.Str(config, "model"); m != "" {
			config["context_window"] = windowValue(m)
		}
	}
	config["reasoning_effort"] = FitEffort(config["reasoning_effort"], ModelEfforts(config, ""))
	// Last, once the address is settled: the provider's own key only goes to the provider's own address.
	config["api_key_env"] = nil
	if jx.Str(config, "auth") != "chatgpt" {
		if p, err := agent.GetProvider(jx.Str(config, "provider")); err == nil {
			if env := agent.KeyEnv(config, p); env != "" {
				config["api_key_env"] = env
			}
		}
	}
	return config
}

// CreateOptions describe a new session.
type CreateOptions struct {
	Interactive bool
	Overrides   M
	NoProject   bool              // not started in a project folder: no AGENTS.md, skills or trust
	Worktree    map[string]string // project, branch, base: a worktree of a project is trusted as the project is
}

func newID() string {
	b := make([]byte, 3)
	_, _ = randRead(b)
	return time.Now().Format("20060102-150405") + "-" + fmt.Sprintf("%x", b)
}

// Create makes a new session directory; an empty cwd gives it a folder of its own under workspaces/.
func Create(cwd string, o CreateOptions) (string, error) {
	sid := newID()
	d := filepath.Join(SessionsDir(), sid)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", err
	}
	project := !o.NoProject
	if cwd == "" {
		project = false
		// Outside the session: trashing its conversation must not remove files a branch still works on.
		cwd = filepath.Join(fsx.Home(), "workspaces", sid)
		if err := os.MkdirAll(cwd, 0o755); err != nil {
			return "", err
		}
	}
	prompt := assets.Prompt
	if o.Interactive {
		prompt += InteractiveNote
	}
	if err := os.WriteFile(filepath.Join(d, "prompt.md"), []byte(prompt), 0o644); err != nil {
		return "", err
	}
	config := NewConfig(cwd, o.Interactive, o.Overrides)
	// Decided once, when the session starts: a folder the person has not said they trust keeps its AGENTS.md and
	// project skills out of the context, wherever the session was started from.
	trustedIn := cwd
	if o.Worktree != nil {
		trustedIn = o.Worktree["project"]
	}
	if _, ok := config["project_instructions"]; !ok {
		t := Trust(trustedIn)
		config["project_instructions"] = project && t != nil && *t
	}
	if !project {
		config["workdir"], config["project_instructions"] = cwd, false
	}
	if _, err := fsx.WriteJSON(filepath.Join(d, "config.json"), config); err != nil {
		return "", err
	}
	var proj any
	if project {
		proj = cwd
	}
	info := M{"id": sid, "cwd": cwd, "project": proj, "created": time.Now().Format("2006-01-02T15:04:05-0700"),
		"interactive": o.Interactive}
	if o.Worktree != nil && project {
		info["project"] = o.Worktree["project"]
		info["worktree"] = M{"branch": o.Worktree["branch"], "base": o.Worktree["base"]}
	}
	_, err := fsx.WriteJSON(filepath.Join(d, "session.json"), info)
	return d, err
}

// Info is what is known of a session for lists.
type Info struct {
	Dir         string
	ID          string
	Cwd         string
	Project     string // "" when it was not started in a project
	Title       string
	Created     string
	Interactive bool
	Turns       int
	Updated     time.Time
	Asked       time.Time // when the person last sent a message: lists are ordered by it
	HasMessages bool
	Meta        M
	Raw         M
}

// ReadInfo reads session.json and the state around it; ok is false for no session.
func ReadInfo(d string) (Info, bool) {
	data := fsx.ReadObject(filepath.Join(d, "session.json"))
	if data == nil {
		return Info{}, false
	}
	metaPath := filepath.Join(d, ".state", "meta.json")
	meta := fsx.ReadObject(metaPath)
	in := Info{Dir: d, ID: jx.Str(data, "id"), Cwd: jx.Str(data, "cwd"), Title: jx.Str(data, "title"),
		Created: jx.Str(data, "created"), Raw: data, Meta: meta}
	if in.ID == "" {
		in.ID = filepath.Base(d)
	}
	if p, ok := data["project"]; ok {
		in.Project, _ = p.(string) // older sessions were always started in a project
	} else {
		in.Project = in.Cwd
	}
	in.Interactive = data["interactive"] != false
	in.Turns = jx.Int(meta["turn"])
	stat := metaPath
	if meta == nil {
		stat = filepath.Join(d, "session.json")
	}
	if st, err := os.Stat(stat); err == nil {
		in.Updated = st.ModTime()
	}
	var records []M
	if raw, err := os.ReadFile(filepath.Join(d, "messages.json")); err == nil && json.Unmarshal(raw, &records) == nil {
		if len(records) > 0 {
			if t, ok := jx.Float(records[len(records)-1]["time"]); ok {
				in.Asked = time.Unix(0, int64(t*1e9))
			}
		}
		in.HasMessages = len(records) > 0
	}
	if in.Asked.IsZero() {
		in.Asked = in.Updated
	}
	if in.Title == "" {
		in.Title = FirstUserText(d)
	}
	return in, true
}

// TranscriptItems reads transcript.json whether wrapped in {"items": [...]} or edited as a bare list.
func TranscriptItems(d string) []M {
	raw, err := os.ReadFile(filepath.Join(d, "transcript.json"))
	if err != nil {
		return nil
	}
	var data any
	if json.Unmarshal(raw, &data) != nil {
		return nil
	}
	if m, ok := data.(map[string]any); ok {
		data = m["items"]
	}
	return jx.Maps(data)
}

// FirstUserText is the person's first words in the session, without the context block that precedes them.
func FirstUserText(d string) string {
	for _, it := range TranscriptItems(d) {
		if jx.Str(it, "role") != "user" {
			continue
		}
		text := ""
		switch c := it["content"].(type) {
		case string:
			text = c
		case []any:
			for _, p := range jx.Maps(c) {
				if s, ok := p["text"].(string); ok {
					text += s
				}
			}
		}
		if i := strings.LastIndex(text, "</context>"); i >= 0 {
			text = text[i+len("</context>"):]
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return ""
		}
		return ClipTitle(strings.SplitN(text, "\n", 2)[0], 80)
	}
	return ""
}

// ClipTitle ends a first line too long to be a title at a word, with an ellipsis: cut mid-word, it reads as a fault.
func ClipTitle(line string, limit int) string {
	r := []rune(line)
	if len(r) <= limit {
		return line
	}
	cut := string(r[:limit-1])
	if space := strings.LastIndex(cut, " "); space >= 0 && len([]rune(cut[:space])) > limit/2 {
		cut = cut[:space] // text without spaces (Chinese, a path) is cut where it is
	}
	return strings.TrimRight(cut, " ,;:-") + "…"
}

func listSessions(keep func(Info) bool) []Info {
	entries, err := os.ReadDir(SessionsDir())
	if err != nil {
		return nil
	}
	var out []Info
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if in, ok := ReadInfo(filepath.Join(SessionsDir(), e.Name())); ok && keep(in) {
			out = append(out, in)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Asked.After(out[j].Asked) })
	return out
}

// All is every session the person has sent a message in or that has run a model call, the latest first.
func All() []Info {
	return listSessions(func(s Info) bool { return s.Turns > 0 || s.HasMessages })
}

// ForCwd is the sessions started in cwd (the interactive ones, unless told otherwise), the latest first.
func ForCwd(cwd string, interactiveOnly bool) []Info {
	return listSessions(func(s Info) bool {
		return s.Cwd == cwd && (s.Turns > 0 || s.HasMessages) && (s.Interactive || !interactiveOnly)
	})
}

// Find is the one session whose ID starts with prefix; "" when none or several do.
func Find(prefix string) string {
	entries, _ := os.ReadDir(SessionsDir())
	var matches []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			matches = append(matches, filepath.Join(SessionsDir(), e.Name()))
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
}

// Fork makes a new session in d's folder holding its conversation (or items, the part of it kept), the journal it
// is shown from, the message records, the images and the file snapshots, titled "… (branch)". d is left as it is,
// and so are the files in the folder: both sessions work on them.
func Fork(d string, items []M) (string, error) {
	if items == nil {
		items = TranscriptItems(d)
	}
	src, _ := ReadInfo(d)
	cwd := src.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	nd, err := Create(cwd, CreateOptions{Interactive: src.Interactive, NoProject: src.Project == ""})
	if err != nil {
		return "", err
	}
	for _, name := range []string{"config.json", "prompt.md", "snapshots.json", "messages.json"} {
		_ = copyFile(filepath.Join(d, name), filepath.Join(nd, name))
	}
	for _, name := range []string{"images", "snapshots.git"} {
		_ = copyTree(filepath.Join(d, name), filepath.Join(nd, name))
	}
	_ = os.MkdirAll(filepath.Join(nd, "log"), 0o755)
	_ = copyFile(filepath.Join(d, "log", "journal.jsonl"), filepath.Join(nd, "log", "journal.jsonl"))
	if _, err := os.Stat(filepath.Join(nd, "messages.json")); err != nil {
		_, _ = fsx.WriteJSON(filepath.Join(nd, "messages.json"), []any{})
	}
	meta := fsx.ReadObject(filepath.Join(d, ".state", "meta.json"))
	if meta == nil {
		meta = M{}
	}
	meta["status"], meta["finish_summary"] = "idle", nil
	_ = os.MkdirAll(filepath.Join(nd, ".state"), 0o755)
	if _, err := fsx.WriteJSON(filepath.Join(nd, ".state", "meta.json"), meta); err != nil {
		return "", err
	}
	cp := agent.New(nd) // writes the transcript with its hash and last good copy
	cp.LogToStderr = false
	if _, err := cp.Start(); err != nil {
		return "", err
	}
	cp.Items = append([]M(nil), items...)
	cp.SaveTranscript(true)
	cp.SaveMeta()
	title := src.Title
	if title == "" {
		title = "Untitled"
	}
	if !strings.HasSuffix(title, "(branch)") {
		title += " (branch)"
	}
	return nd, SetTitle(nd, title)
}

// Trash takes a session out of every list by moving it to trash/ (not deleted, so a mistake can be undone).
// Refused while a turn runs in it elsewhere.
func Trash(d string) (string, error) {
	_ = os.MkdirAll(filepath.Join(d, ".state"), 0o755)
	// Held until the folder has moved: a turn starting meanwhile in another Freeflight is refused.
	l, err := fsx.TryLock(filepath.Join(d, ".state", "session.lock"))
	if errors.Is(err, fsx.ErrLocked) {
		return "", errors.New("the model is working in that session in another Freeflight; stop it there first")
	}
	if err != nil {
		return "", err
	}
	defer l.Unlock()
	target := filepath.Join(fsx.Home(), "trash", filepath.Base(d))
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	if _, err := os.Stat(target); err == nil {
		target = fmt.Sprintf("%s-%d", target, time.Now().Unix())
	}
	// Write the timestamp before the session becomes visible to gc.
	_ = os.WriteFile(filepath.Join(d, trashedAt), nil, 0o644)
	return target, os.Rename(d, target)
}

// SetTitle names a session.
func SetTitle(d, title string) error {
	path := filepath.Join(d, "session.json")
	data := fsx.ReadObject(path)
	if data == nil {
		return fmt.Errorf("%s has no session.json", d)
	}
	data["title"] = title
	_, err := fsx.WriteJSON(path, data)
	return err
}

// TitlePrompt asks a model to name a conversation.
const TitlePrompt = "You name conversations. Given the start of one, reply with a title for it and nothing else: " +
	"at most six words, in the language the person writes in, without quotes, Markdown or a full stop. Do not call " +
	"a tool."

// AutoTitles: whether sessions are named by their model.
func AutoTitles() bool { return LoadSettings()["session_titles"] != "off" }

// AutoTitle names a session after its first exchange, with one small call to its own model, and keeps the name.
// Nothing is done when the person named it already, or when the call fails. The model of the session never sees
// this call, and its tokens are not in the session's cost.
func AutoTitle(d string) string {
	if jx.Str(fsx.ReadObject(filepath.Join(d, "session.json")), "title") != "" {
		return ""
	}
	asked, said := "", ""
	for _, e := range Timeline(d) {
		if asked == "" && e.Kind == "user" && !e.Queued {
			asked = strings.TrimSpace(e.Text)
		}
		if said == "" && e.Kind == "assistant" {
			said = strings.TrimSpace(e.Text)
		}
	}
	if asked == "" {
		return ""
	}
	cfg := fsx.ReadObject(filepath.Join(d, "config.json"))
	if cfg == nil {
		return ""
	}
	td, err := os.MkdirTemp("", "freeflight-title-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(td)
	h := filepath.Join(td, "title")
	_ = os.MkdirAll(h, 0o755)
	cfg["workdir"], cfg["reasoning_effort"], cfg["max_turns"] = td, "low", 1.0
	cfg["status_line"], cfg["progress_updates"] = false, false
	_, _ = fsx.WriteJSON(filepath.Join(h, "config.json"), cfg)
	_ = os.WriteFile(filepath.Join(h, "prompt.md"), []byte(TitlePrompt), 0o644)
	a := agent.New(h)
	a.LogToStderr = false
	if _, err := a.Start(); err != nil {
		return ""
	}
	text := "The person wrote:\n" + clipRunes(asked, 2000)
	if said != "" {
		text += "\n\nThe reply began:\n" + clipRunes(said, 1000)
	}
	reply, ok := a.OneShot(text)
	if !ok {
		return ""
	}
	title := CleanTitle(reply)
	if title == "" || jx.Str(fsx.ReadObject(filepath.Join(d, "session.json")), "title") != "" {
		return "" // named by the person meanwhile: theirs stays
	}
	if SetTitle(d, title) != nil {
		return ""
	}
	return title
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

var titleLabel = regexp.MustCompile(`(?i)^(title|标题)\s*[:：]\s*`)

// CleanTitle takes a title out of a model's reply: **Title: "x"** gives x.
func CleanTitle(reply string) string {
	line := ""
	for _, x := range strings.Split(strings.TrimSpace(reply), "\n") {
		if strings.TrimSpace(x) != "" {
			line = x
			break
		}
	}
	for i := 0; i < 2; i++ {
		line = strings.TrimSpace(line)
		line = strings.TrimSpace(strings.TrimLeft(line, "#"))
		line = strings.TrimSpace(strings.Trim(line, "*_`\"'“”‘’「」『』"))
		line = titleLabel.ReplaceAllString(line, "")
	}
	line = strings.TrimSpace(strings.TrimRight(line, ".。!！"))
	return clipRunes(line, 80)
}

func copyFile(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	st, _ := os.Stat(src)
	return os.WriteFile(dst, raw, st.Mode().Perm())
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		return copyFile(path, target)
	})
}
