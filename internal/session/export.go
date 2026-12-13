package session

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/version"
)

// A session's history from its journal, for the resume replay and the exports. The journal records everything
// that happened, including what the model later cut from its own context. Attached images are stored in images/ in
// the order they were sent; each user entry says how many it carried.

// Entry is one thing that happened in a session.
type Entry struct {
	Kind string // user, shared, assistant, reasoning, bash, (other tools), finish, edit, compaction,
	// compaction_failed, interrupt, refusal, changes, step, turn_end, rewind
	Text    string
	Queued  bool
	Images  int
	TS      float64
	Partial bool
	Stopped bool
	Args    M
	Result  M // the tool_result record
	Data    M // the journal record, for edits, compactions, steps
}

// Journal reads log/journal.jsonl.
func Journal(d string) []M {
	f, err := os.Open(filepath.Join(d, "log", "journal.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []M
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<30)
	for sc.Scan() {
		var m M
		if json.Unmarshal(sc.Bytes(), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// UserText is a message as the person wrote it: without the project context Freeflight put before the first one.
func UserText(text string) string {
	if strings.HasPrefix(text, "<context>") {
		if _, after, ok := strings.Cut(text, "</context>"); ok {
			text = after
		} else {
			text = ""
		}
	}
	return strings.TrimSpace(text)
}

var partialArg = regexp.MustCompile(`^\{"(\w+)": "`)

// toolArgs reads a tool call's arguments from the journal. Before 0.1 the journal kept only the first 3000
// characters of their JSON; such a call's first string value is read as far as it goes ("_partial").
func toolArgs(raw string, known map[string]M) M {
	if raw == "" {
		raw = "{}"
	}
	var v any
	if json.Unmarshal([]byte(raw), &v) == nil {
		m, _ := v.(map[string]any)
		if m == nil {
			m = M{}
		}
		return m
	}
	if k, ok := known[raw]; ok {
		return k
	}
	if loc := partialArg.FindStringSubmatchIndex(raw); loc != nil {
		key := raw[loc[2]:loc[3]]
		body := raw[loc[1]:]
		for cut := 0; cut < 8 && cut <= len(body); cut++ { // back off past a half-written escape at the cut
			var s string
			if json.Unmarshal([]byte(`"`+body[:len(body)-cut]+`"`), &s) == nil {
				return M{key: s, "_partial": true}
			}
		}
	}
	return M{"_truncated": raw}
}

const oldTextCut = 4000 // before 0.1 the journal kept this many characters of a reply

func knownCalls(d string) map[string]M {
	out := map[string]M{}
	for _, it := range TranscriptItems(d) {
		if jx.Str(it, "role") == "assistant" {
			if c, ok := it["content"].([]any); ok {
				text := ""
				for _, p := range jx.Maps(c) {
					text += jx.Text(orNil(p["text"]))
				}
				if r := []rune(text); len(r) > oldTextCut {
					out["text:"+string(r[:oldTextCut])] = M{"text": text}
				}
			}
		}
		if s, ok := it["arguments"].(string); ok {
			var args M
			if json.Unmarshal([]byte(s), &args) == nil && args != nil {
				raw, _ := json.Marshal(args)
				out[clipRunes(string(raw), 3000)] = args
			}
		}
	}
	return out
}

// Timeline is the session's entries in order. A rewind takes back everything from the message it went back before.
func Timeline(d string) []Entry {
	var out []Entry
	for _, e := range rawTimeline(d) {
		if e.Kind != "rewind" {
			out = append(out, e)
			continue
		}
		var starts []int
		for i, x := range out {
			if x.Kind == "user" && !x.Queued {
				starts = append(starts, i)
			}
		}
		n := jx.Int(e.Data["users"])
		cut := len(out)
		if n < len(starts) {
			cut = starts[n]
		}
		out = out[:cut]
	}
	return out
}

func rawTimeline(d string) []Entry {
	var out []Entry
	var pending *Entry
	known := knownCalls(d)
	flush := func(stopped bool) {
		if pending != nil {
			pending.Stopped = stopped
			out = append(out, *pending)
			pending = nil
		}
	}
	for _, ev := range Journal(d) {
		kind := jx.Str(ev, "kind")
		ts, _ := jx.Float(ev["ts"])
		switch kind {
		case "user", "interrupt", "assistant", "rewind": // a tool call that never got a result
			flush(kind == "interrupt")
		}
		switch kind {
		case "user":
			text := jx.Text(orNil(ev["text"]))
			if jx.Truthy(ev["context_only"]) {
				out = append(out, Entry{Kind: "shared", Text: text})
			} else {
				out = append(out, Entry{Kind: "user", Text: UserText(text), Queued: jx.Truthy(ev["queued"]),
					Images: jx.Int(ev["images"]), TS: ts})
			}
		case "assistant":
			text := jx.Text(orNil(ev["text"]))
			e := Entry{Kind: "assistant", Text: text, TS: ts}
			if len([]rune(text)) == oldTextCut {
				if whole, ok := known["text:"+text]; ok {
					e.Text = jx.Str(whole, "text")
				} else {
					e.Partial = true
				}
			}
			out = append(out, e)
		case "tool_call":
			flush(false)
			args := toolArgs(jx.Text(orNil(ev["args"])), known)
			if jx.Str(ev, "tool") == "finish" { // sessions recorded while the model ended a task with finish
				out = append(out, Entry{Kind: "finish", Text: jx.Text(orNil(args["summary"])),
					Partial: jx.Truthy(args["_partial"]), TS: ts})
			} else {
				pending = &Entry{Kind: jx.Text(orNil(ev["tool"])), Args: args}
			}
		case "tool_result":
			if pending != nil && pending.Kind == jx.Str(ev, "tool") {
				pending.Result = ev
				out = append(out, *pending)
				pending = nil
			}
		case "transcript_edit":
			out = append(out, Entry{Kind: "edit", Data: ev})
		case "compaction", "compaction_failed", "rewind", "refusal", "changes", "turn_end":
			out = append(out, Entry{Kind: kind, Data: ev, TS: ts})
		case "interrupt":
			out = append(out, Entry{Kind: "interrupt", TS: ts})
		case "reasoning":
			out = append(out, Entry{Kind: "reasoning", Text: jx.Text(orNil(ev["text"])), TS: ts})
		case "model_call":
			out = append(out, Entry{Kind: "step", Data: ev})
		}
	}
	flush(false)
	return out
}

// BashOutput is a command's full output from its output file, without the "$ command" line the file starts with.
func BashOutput(e Entry) string {
	raw, err := os.ReadFile(jx.Text(orNil(e.Result["output"])))
	if err != nil {
		return ""
	}
	text := strings.ToValidUTF8(string(raw), "�")
	if cmd, ok := e.Args["command"].(string); ok && strings.HasPrefix(text, "$ "+cmd+"\n") {
		return text[len("$ "+cmd+"\n"):]
	}
	if _, after, ok := strings.Cut(text, "\n"); ok {
		return after
	}
	return text
}

// StoredImages are the images attached in the session, in the order they were sent.
func StoredImages(d string) []string {
	entries, err := os.ReadDir(filepath.Join(d, "images"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		out = append(out, filepath.Join(d, "images", e.Name()))
	}
	sort.Strings(out)
	return out
}

// StoreImage keeps an attached image in the session's images/ folder.
func StoreImage(d string, data []byte) (string, error) {
	folder := filepath.Join(d, "images")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif",
		"image/webp": ".webp"}[agent.ImageMime(data)]
	if ext == "" {
		ext = ".bin"
	}
	number := 0
	for _, p := range StoredImages(d) {
		stem := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		if n, err := strconv.Atoi(stem); err == nil && n > number {
			number = n
		}
	}
	for number++; ; number++ {
		path := filepath.Join(folder, fmt.Sprintf("%04d%s", number, ext))
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if os.IsExist(err) { // another writer may have chosen this number meanwhile
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		f.Close()
		return path, err
	}
}

// ---- notes shared by the interfaces -------------------------------------------------------------------------- //

// Kfmt is a token count in short: 1.2K, 3.4M.
func Kfmt(n float64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", n/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fK", n/1e3)
	}
	return strconv.Itoa(int(n))
}

// EditNote says what a context edit did, in tokens ("48.2K → ≈9.6K tokens (-80%)"); in items when no request has
// reported usage yet.
func EditNote(data M) string {
	t0 := jx.Int(data["tokens_before"])
	note := ""
	if t1, ok := jx.Float(data["tokens_after_est"]); t0 > 0 && ok && data["tokens_after_est"] != nil {
		note = fmt.Sprintf("%s → ≈%s tokens (%+.0f%%)", Kfmt(float64(t0)), Kfmt(t1), 100*(t1-float64(t0))/float64(t0))
	} else {
		before, after := data["before"], data["after"]
		if before == nil {
			before, after = data["items_before"], data["items_after"]
		}
		note = fmt.Sprintf("%v → %v items", jx.Text(before), jx.Text(after))
	}
	if images := jx.Int(data["images_after"]) - jx.Int(data["images_before"]); images != 0 {
		s := "s"
		if images == 1 || images == -1 {
			s = ""
		}
		note += fmt.Sprintf(" · %+d image%s", images, s)
	}
	return note
}

// ViewedNote describes the images a model put into its context to view them: "2 images · 1400×954, 1400×954".
func ViewedNote(viewed []any) string {
	var sizes []string
	for _, v := range jx.Maps(viewed) {
		if jx.Truthy(v["w"]) {
			sizes = append(sizes, fmt.Sprintf("%d×%d", jx.Int(v["w"]), jx.Int(v["h"])))
		} else {
			sizes = append(sizes, fmt.Sprintf("%d KB", jx.Int(v["kb"])))
		}
	}
	shown := strings.Join(sizes[:min(3, len(sizes))], ", ")
	if len(sizes) > 3 {
		shown += fmt.Sprintf(", +%d", len(sizes)-3)
	}
	s := "s"
	if len(viewed) == 1 {
		s = ""
	}
	return fmt.Sprintf("%d image%s · %s", len(viewed), s, shown)
}

// CompactionNote describes a compaction (or why one was skipped).
func CompactionNote(data M) string {
	if e := jx.Str(data, "error"); e != "" {
		return "Context compaction skipped: " + e
	}
	head := "Context compacted"
	if jx.Truthy(data["fallback"]) {
		head = "Context nearly full, compacted as a fallback"
	}
	return fmt.Sprintf("%s: %s → ~%s tokens; original transcript archived", head,
		agent.Commas(jx.Int(data["tokens_before"])), agent.Commas(jx.Int(data["estimated_tokens_after"])))
}

// ---- Markdown ------------------------------------------------------------------------------------------------ //

// ExportMarkdown is the whole session as Markdown, from its journal: every message, command, output and context
// edit, including what the model later removed from its own context.
func ExportMarkdown(d string, maxOutputLines int) string {
	s, _ := ReadInfo(d)
	cfg := readObject(filepath.Join(d, "config.json"))
	title := s.Title
	if title == "" {
		title = filepath.Base(d)
	}
	provider := jx.Str(cfg, "provider")
	if provider == "" {
		provider = "openai-responses"
	}
	out := []string{"# " + title, "", fmt.Sprintf("Freeflight session `%s` · %s · %s %s · started %s",
		filepath.Base(d), s.Cwd, provider, jx.Text(cfg["model"]), s.Created), ""}
	const fence = "````"
	open := false
	known := knownCalls(d)
	for _, ev := range Journal(d) {
		kind := jx.Str(ev, "kind")
		if open && (kind == "user" || kind == "assistant" || kind == "tool_call" || kind == "transcript_edit" ||
			kind == "interrupt") {
			out = append(out, fence, "")
			open = false
		}
		switch {
		case kind == "user" && !jx.Truthy(ev["context_only"]):
			head := "## You"
			if jx.Truthy(ev["queued"]) {
				head += " (queued while the model worked)"
			}
			out = append(out, head, "", UserText(jx.Text(orNil(ev["text"]))), "")
		case kind == "user":
			out = append(out, "## You (shared)", "", fence+"text", jx.Text(orNil(ev["text"])), fence, "")
		case kind == "assistant" && jx.Truthy(ev["text"]):
			out = append(out, "## Model", "", jx.Text(ev["text"]), "")
		case kind == "tool_call":
			args := toolArgs(jx.Text(orNil(ev["args"])), known)
			switch jx.Str(ev, "tool") {
			case "bash":
				out = append(out, fence+"console", "$ "+jx.Text(orNil(args["command"])))
				open = true
			case "apply_patch":
				out = append(out, fence+"diff", strings.TrimSpace(jx.Text(orNil(args["patch"]))), fence, "")
			case "finish":
				out = append(out, "**Finished:** "+jx.Text(orNil(args["summary"])), "")
			default:
				raw, _ := json.Marshal(args)
				out = append(out, fmt.Sprintf("`%s` %s", jx.Text(ev["tool"]), raw), "")
			}
		case kind == "tool_result" && jx.Str(ev, "tool") == "bash":
			if !open {
				out = append(out, fence+"console")
			}
			text := ""
			if raw, err := os.ReadFile(jx.Text(orNil(ev["output"]))); err == nil {
				t := strings.ToValidUTF8(string(raw), "�")
				if _, after, ok := strings.Cut(t, "\n"); ok {
					t = after
				}
				text = t
			}
			body := splitLines(strings.TrimRight(text, "\n"))
			if len(body) > maxOutputLines {
				half := maxOutputLines / 2
				body = append(append(append([]string(nil), body[:half]...),
					fmt.Sprintf("… %d lines …", len(body)-maxOutputLines)), body[len(body)-half:]...)
			}
			status := fmt.Sprintf("exit %s", jx.Text(ev["exit_code"]))
			if jx.Truthy(ev["killed"]) {
				status = "killed (timeout)"
			}
			out = append(out, body...)
			out = append(out, fmt.Sprintf("[%s, %ss]", status, pyNum(ev["duration_s"])), fence, "")
			open = false
		case kind == "transcript_edit" && jx.Truthy(ev["viewed"]):
			out = append(out, "> ◉ The model viewed "+ViewedNote(jx.List(ev, "viewed")), "")
		case kind == "transcript_edit":
			who := "The model edited"
			if jx.Str(ev, "when") == "between turns" {
				who = "You edited"
			}
			out = append(out, fmt.Sprintf("> ↺ %s the context: %s", who, EditNote(ev)), "")
		case kind == "interrupt":
			out = append(out, "> ⏹ interrupted", "")
		}
	}
	if open {
		out = append(out, fence, "")
	}
	if m := s.Meta; len(m) > 0 {
		inp := jx.Int(m["input_tokens"])
		cached := 0.0
		if inp > 0 {
			cached = 100 * float64(jx.Int(m["cached_tokens"])) / float64(inp)
		}
		cost := "cost unknown"
		if m["cost_known"] != false {
			c, _ := jx.Float(m["cost_usd"])
			cost = fmt.Sprintf("$%.2f at API prices", c)
		}
		out = append(out, "---", "", fmt.Sprintf("%d model calls · %d tool calls · input %s tokens (%.0f%% cached) · "+
			"output %s · %s", jx.Int(m["model_calls"]), jx.Int(m["tool_calls"]), agent.Commas(inp), cached,
			agent.Commas(jx.Int(m["output_tokens"])), cost), "")
	}
	return strings.Join(out, "\n")
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// pyNum shows a JSON number the way Python prints it (1.0, 12.3).
func pyNum(v any) string {
	f, ok := v.(float64)
	if !ok {
		return jx.Text(orNil(v))
	}
	if f == math.Trunc(f) {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func readObject(path string) M {
	raw, err := os.ReadFile(path)
	if err != nil {
		return M{}
	}
	var m M
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return M{}
	}
	return m
}

// ---- HTML ---------------------------------------------------------------------------------------------------- //

const maxHTMLOutputLines = 400

const exportCSS = `
:root { --bg:#ffffff; --fg:#1f2328; --dim:#6e7781; --card:#f6f8fa; --line:#d8dee4; --accent:#0e8a7e; --ok:#1a7f37;
  --err:#cf222e; --add:#dafbe1; --del:#ffebe9; --code:#eff1f3; --you:#eef6f5; }
@media (prefers-color-scheme: dark) { :root { --bg:#0d1117; --fg:#e6edf3; --dim:#8b949e; --card:#161b22; --line:#30363d;
  --accent:#4fd1c5; --ok:#4eba65; --err:#ff6b6b; --add:#12301d; --del:#3d1a20; --code:#1f242c; --you:#122624; } }
* { box-sizing:border-box; }
body { margin:0; background:var(--bg); color:var(--fg); font:15px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",
  Helvetica,Arial,sans-serif; }
main { max-width:880px; margin:0 auto; padding:40px 20px 80px; }
header h1 { font-size:24px; line-height:1.3; margin:0 0 8px; }
.meta { color:var(--dim); font-size:13px; }
.stats { display:flex; flex-wrap:wrap; gap:8px; margin:16px 0 32px; }
.stat { background:var(--card); border:1px solid var(--line); border-radius:8px; padding:6px 12px; font-size:13px; }
.stat b { display:block; font-size:16px; }
.entry { margin:18px 0; }
.you { background:var(--you); border-left:3px solid var(--accent); border-radius:6px; padding:10px 14px;
  white-space:pre-wrap; overflow-wrap:anywhere; }
.label { font-size:12px; color:var(--dim); text-transform:uppercase; letter-spacing:.04em; margin-bottom:4px; }
.reply > :first-child { margin-top:0; } .reply > :last-child { margin-bottom:0; }
.reply pre, pre.out { background:var(--code); border-radius:6px; padding:10px 12px; overflow-x:auto; font-size:13px;
  line-height:1.45; }
code { font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace; font-size:.92em; }
.reply :not(pre) > code { background:var(--code); padding:1px 5px; border-radius:4px; }
.reply table { border-collapse:collapse; } .reply td, .reply th { border:1px solid var(--line); padding:4px 10px; }
details.tool { border:1px solid var(--line); border-radius:8px; background:var(--card); }
details.tool > summary { cursor:pointer; padding:8px 12px; list-style:none; display:flex; gap:8px; align-items:baseline;
  font-size:14px; }
details.tool > summary::-webkit-details-marker { display:none; }
details.tool[open] > summary { border-bottom:1px solid var(--line); }
.dot { color:var(--ok); } .bad .dot { color:var(--err); }
.name { font-weight:600; } .arg { font-family:ui-monospace,Menlo,monospace; font-size:13px; overflow:hidden;
  text-overflow:ellipsis; white-space:nowrap; flex:1; min-width:0; }
.side { color:var(--dim); font-size:12px; white-space:nowrap; }
details.tool .body { padding:4px 12px 12px; }
pre.out { margin:8px 0 0; white-space:pre-wrap; overflow-wrap:anywhere; }
.note { color:var(--dim); font-size:13px; text-align:center; margin:22px 0; }
.note::before, .note::after { content:"—"; margin:0 8px; color:var(--line); }
.done { border-left:3px solid var(--ok); padding:2px 14px; }
img.att { max-width:100%; border-radius:6px; border:1px solid var(--line); margin-top:8px; display:block; }
footer { color:var(--dim); font-size:12px; margin-top:48px; text-align:center; }
`

var markdown = goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough))

func mdHTML(text string) string {
	var b bytes.Buffer
	if err := markdown.Convert([]byte(text), &b); err != nil {
		return "<p>" + html.EscapeString(text) + "</p>"
	}
	return b.String()
}

func imgHTML(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	mime := agent.ImageMime(data)
	if mime == "" || len(data) > 8_000_000 {
		return ""
	}
	return fmt.Sprintf(`<img class="att" alt="%s" src="data:%s;base64,%s">`, html.EscapeString(filepath.Base(path)),
		mime, base64.StdEncoding.EncodeToString(data))
}

func toolHTML(cls, name, arg, side, body string) string {
	return fmt.Sprintf(`<details class="tool %s"><summary><span class="dot">●</span><span class="name">%s</span>`+
		`<span class="arg">%s</span><span class="side">%s</span></summary><div class="body">%s</div></details>`,
		cls, html.EscapeString(name), html.EscapeString(arg), html.EscapeString(side), body)
}

// ExportHTML is the session as one self-contained HTML page.
func ExportHTML(d string) string {
	s, _ := ReadInfo(d)
	cfg := readObject(filepath.Join(d, "config.json"))
	title := s.Title
	if title == "" {
		title = filepath.Base(d)
	}
	images := StoredImages(d)
	next := 0
	var out []string
	for _, e := range Timeline(d) {
		switch e.Kind {
		case "user":
			pics := ""
			for i := 0; i < e.Images && next < len(images); i++ {
				pics += imgHTML(images[next])
				next++
			}
			label := "You"
			if e.Queued {
				label += " · sent while the model worked"
			}
			out = append(out, fmt.Sprintf(`<div class="entry"><div class="label">%s</div><div class="you">%s</div>%s</div>`,
				label, html.EscapeString(e.Text), pics))
		case "shared":
			out = append(out, `<div class="entry"><div class="label">You · shared output</div><pre class="out">`+
				html.EscapeString(e.Text)+`</pre></div>`)
		case "assistant":
			out = append(out, `<div class="entry reply">`+mdHTML(e.Text)+`</div>`)
		case "bash":
			r := e.Result
			command := jx.Text(orNil(e.Args["command"]))
			if command == "" {
				command = jx.Text(orNil(e.Args["_truncated"]))
			}
			ok := r != nil && jx.Int(r["exit_code"]) == 0 && r["exit_code"] != nil && !jx.Truthy(r["killed"])
			side := "interrupted"
			if r != nil {
				side = "exit " + jx.Text(r["exit_code"])
				if jx.Truthy(r["killed"]) {
					side = "killed (timeout)"
				}
				if r["duration_s"] != nil {
					side += " · " + pyNum(r["duration_s"]) + "s"
				}
			}
			lines := splitLines(strings.TrimRight(BashOutput(e), "\n"))
			if len(lines) > maxHTMLOutputLines {
				half := maxHTMLOutputLines / 2
				lines = append(append(append([]string(nil), lines[:half]...),
					fmt.Sprintf("… %d lines …", len(lines)-maxHTMLOutputLines)), lines[len(lines)-half:]...)
			}
			body := `<pre class="out"><code>$ ` + html.EscapeString(command) + `</code></pre>`
			if len(lines) > 0 {
				body += `<pre class="out">` + html.EscapeString(strings.Join(lines, "\n")) + `</pre>`
			}
			cls := ""
			if !ok {
				cls = "bad"
			}
			first := strings.SplitN(command, "\n", 2)[0]
			out = append(out, `<div class="entry">`+toolHTML(cls, "Bash", first, side, body)+`</div>`)
		case "finish":
			cut := ""
			if e.Partial {
				cut = `<p class="note">… the rest of this reply was not kept in the log</p>`
			}
			out = append(out, `<div class="entry done reply">`+mdHTML(e.Text)+cut+`</div>`)
		case "edit":
			if v := jx.List(e.Data, "viewed"); len(v) > 0 {
				out = append(out, `<div class="entry">`+toolHTML("", "View", ViewedNote(v), "", "")+`</div>`)
				continue
			}
			who := "The model edited its context"
			if jx.Str(e.Data, "when") == "between turns" {
				who = "You edited the context"
			}
			out = append(out, `<div class="note">✂ `+who+": "+html.EscapeString(EditNote(e.Data))+`</div>`)
		case "compaction", "compaction_failed":
			out = append(out, `<div class="note">`+html.EscapeString(CompactionNote(e.Data))+`</div>`)
		case "interrupt":
			out = append(out, `<div class="note">Interrupted</div>`)
		case "refusal":
			out = append(out, `<div class="note">The model declined to continue</div>`)
		}
	}
	var stats [][2]string
	if m := s.Meta; len(m) > 0 {
		inp := jx.Int(m["input_tokens"])
		cached := "–"
		if inp > 0 {
			cached = fmt.Sprintf("%.0f%%", 100*float64(jx.Int(m["cached_tokens"]))/float64(inp))
		}
		chatgpt := jx.Str(m, "auth") == "chatgpt"
		cost := "unknown"
		if m["cost_known"] != false {
			c, _ := jx.Float(m["cost_usd"])
			cost = fmt.Sprintf("$%.2f", c)
			if chatgpt {
				cost = "≈" + cost
			}
		}
		costLabel := "Cost"
		if chatgpt {
			costLabel = "Cost at API prices"
		}
		stats = [][2]string{{"Model calls", strconv.Itoa(jx.Int(m["model_calls"]))},
			{"Tool calls", strconv.Itoa(jx.Int(m["tool_calls"]))}, {"Input tokens", agent.Commas(inp)},
			{"Cached", cached}, {"Output tokens", agent.Commas(jx.Int(m["output_tokens"]))}, {costLabel, cost},
			{"Context edits", strconv.Itoa(jx.Int(m["transcript_edits"]))}}
	}
	started := strings.ReplaceAll(s.Created, "T", " ")
	if len(started) > 16 {
		started = started[:16]
	}
	var head strings.Builder
	fmt.Fprintf(&head, `<header><h1>%s</h1><div class="meta">%s · %s · %s · started %s</div></header>`,
		html.EscapeString(title), html.EscapeString(jx.Text(orNil(cfg["model"]))),
		html.EscapeString(jx.Text(orNil(cfg["reasoning_effort"]))), html.EscapeString(s.Cwd), html.EscapeString(started))
	head.WriteString(`<div class="stats">`)
	for _, st := range stats {
		fmt.Fprintf(&head, `<div class="stat"><b>%s</b>%s</div>`, html.EscapeString(st[1]), html.EscapeString(st[0]))
	}
	head.WriteString("</div>")
	return `<!doctype html><html lang="en"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width, initial-scale=1">` +
		"<title>" + html.EscapeString(title) + " · Freeflight</title><style>" + exportCSS + "</style></head><body><main>" +
		head.String() + strings.Join(out, "\n") +
		fmt.Sprintf("<footer>Exported from Freeflight %s on %s · session %s</footer></main></body></html>\n",
			version.Version, time.Now().Format("2006-01-02 15:04"), html.EscapeString(filepath.Base(d)))
}
