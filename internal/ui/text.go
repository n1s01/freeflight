package ui

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/session"
)

// The thread: a turn hangs off one vertical line; each step is a branch, the turn's receipt closes it.
const (
	Pipe    = " │"
	Branch  = " ├─ "
	Close   = " ╰─ "
	Indent  = " │    "
	Stopped = "[stopped]" // the result of a command the person stopped, which never sent one

	FailedLines, FailedShown = 8, 3
	WaitNote                 = 5 * time.Second // without a byte back before "Waiting for …"
)

var escapes = regexp.MustCompile("\x1b\\[[0-9;?<>=]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|" +
	"\x1b[()][A-Z0-9]|[\x00-\x08\x0b-\x1f\x7f]")

// Clean removes terminal control sequences from text the model or a command wrote: written raw, they would act on
// the terminal (clear it, move the cursor, set the clipboard) instead of being read. Newlines and tabs stay.
func Clean(s string) string { return escapes.ReplaceAllString(s, "") }

// Fit cuts s to width cells, with "…" where it was cut.
func Fit(s string, width int) string {
	if width < 1 {
		width = 1
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	return ansi.Truncate(s, width, "…")
}

// BashParts splits a bash result into its output, whether it succeeded, and its status ("2.0s", "exit 1 · 2.0s").
func BashParts(result string) (string, bool, string) {
	body, tail := result, ""
	if i := strings.LastIndex(result, "\n"); i >= 0 {
		body, tail = result[:i], result[i+1:]
	} else {
		body, tail = "", result
	}
	if !strings.HasPrefix(tail, "[") {
		body, tail = result, ""
	}
	ok := strings.HasPrefix(tail, "[exit 0")
	parts := []string{"not run"}
	if tail != "" {
		parts = strings.Split(strings.Trim(tail, "[]"), ", ")
	}
	if ok {
		parts = parts[1:]
	}
	return body, ok, strings.Join(parts, " · ")
}

// TailLines are the last limit lines of a command's output, where a failure says why.
func TailLines(body string, limit int, hint string) []string {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if len(lines) <= limit {
		return lines
	}
	return append([]string{fmt.Sprintf("… +%d earlier lines%s", len(lines)-limit+1, hint)}, lines[len(lines)-limit+1:]...)
}

var kinds = []struct{ key, doing, did, one, many string }{
	{"search", "Searching for", "Searched for", "pattern", "patterns"},
	{"read", "Reading", "Read", "file", "files"},
	{"list", "Listing", "Listed", "directory", "directories"},
	{"run", "Running", "Ran", "shell command", "shell commands"},
}

var (
	searchCmds = map[string]bool{"grep": true, "rg": true, "ag": true, "ack": true, "find": true, "fd": true,
		"git grep": true}
	readCmds = map[string]bool{"cat": true, "head": true, "tail": true, "less": true, "more": true, "nl": true,
		"wc": true, "bat": true}
	listCmds = map[string]bool{"ls": true, "tree": true, "du": true, "exa": true, "eza": true}
	// writes to a file (not to /dev/null or another descriptor): `cat > f << EOF` writes, it does not read
	writesTo = regexp.MustCompile(`\btee\b|\bsed\s+(?:-\w+\s+)*-i|\s-(?:delete|exec)\b`)
	devNull  = regexp.MustCompile(`^/dev/null\b`)
	segments = regexp.MustCompile(`\s*(?:&&|\|\||;|\||\n)\s*`)
	skipped  = map[string]bool{"cd": true, "export": true, "set": true, "source": true, ".": true, "pushd": true,
		"popd": true}
)

// writes: the command writes to a file (not to /dev/null or another descriptor): `cat > f << EOF` writes, it does
// not read.
func writes(command string) bool {
	if writesTo.MatchString(command) {
		return true
	}
	for i := 0; i < len(command); i++ {
		if command[i] != '>' || (i > 0 && (command[i-1] == '&' || command[i-1] >= '0' && command[i-1] <= '9')) {
			continue
		}
		rest := command[i+1:]
		rest = strings.TrimPrefix(rest, ">")
		rest = strings.TrimLeft(rest, " \t\n")
		if rest != "" && rest[0] != '&' && !devNull.MatchString(rest) {
			return true
		}
	}
	return false
}

// CommandKind is search, read, list or run, from the first command that is not a cd or an export.
func CommandKind(command string) string {
	if writes(command) {
		return "run"
	}
	for _, seg := range segments.Split(strings.TrimSpace(command), -1) {
		words := strings.Fields(seg)
		if len(words) == 0 || skipped[words[0]] {
			continue
		}
		first := words[0]
		if len(words) > 1 && first == "git" && words[1] == "grep" {
			first = "git grep"
		}
		switch {
		case searchCmds[first]:
			return "search"
		case readCmds[first]:
			return "read"
		case listCmds[first]:
			return "list"
		}
		return "run"
	}
	return "run"
}

// SummaryText: "Read 2 files, ran 1 shell command", or while one runs "Reading 2 files, running 1 shell command…".
// bold renders the counts.
func SummaryText(commands []string, active bool, bold func(string) string) string {
	counts := map[string]int{}
	for _, c := range commands {
		counts[CommandKind(c)]++
	}
	var b strings.Builder
	i := 0
	for _, k := range kinds {
		n := counts[k.key]
		if n == 0 {
			continue
		}
		verb := k.did
		if active {
			verb = k.doing
		}
		if i > 0 {
			verb = ", " + strings.ToLower(verb[:1]) + verb[1:]
		}
		noun := k.many
		if n == 1 {
			noun = k.one
		}
		b.WriteString(verb + " " + bold(fmt.Sprint(n)) + " " + noun)
		i++
	}
	if active {
		b.WriteString("…")
	}
	return b.String()
}

var irregular = map[string]string{
	"being": "was", "beginning": "began", "breaking": "broke", "bringing": "brought", "building": "built",
	"buying": "bought", "catching": "caught", "choosing": "chose", "coming": "came", "cutting": "cut",
	"dealing": "dealt", "digging": "dug", "doing": "did", "drawing": "drew", "feeling": "felt", "finding": "found",
	"getting": "got", "giving": "gave", "going": "went", "having": "had", "hitting": "hit", "holding": "held",
	"keeping": "kept", "knowing": "knew", "laying": "laid", "leading": "led", "leaving": "left", "letting": "let",
	"losing": "lost", "making": "made", "meaning": "meant", "meeting": "met", "paying": "paid", "putting": "put",
	"reading": "read", "running": "ran", "saying": "said", "seeing": "saw", "seeking": "sought", "selling": "sold",
	"sending": "sent", "setting": "set", "shooting": "shot", "showing": "showed", "sitting": "sat",
	"speaking": "spoke", "spending": "spent", "splitting": "split", "standing": "stood", "sticking": "stuck",
	"taking": "took", "teaching": "taught", "telling": "told", "thinking": "thought", "understanding": "understood",
	"winning": "won", "writing": "wrote",
}

var notVerbs = map[string]bool{"anything": true, "billing": true, "ceiling": true, "evening": true,
	"everything": true, "morning": true, "nothing": true, "pricing": true, "something": true, "spring": true,
	"string": true, "thing": true, "things": true}

func isAlpha(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z') {
			return false
		}
	}
	return true
}

func past(word string) (string, bool) {
	low := strings.ToLower(word)
	if !strings.HasSuffix(low, "ing") || len(low) < 5 || !isAlpha(low) || notVerbs[low] {
		return "", false
	}
	done := ""
	for _, prefix := range []string{"", "re", "un", "over", "out", "mis", "under"} {
		if strings.HasPrefix(low, prefix) {
			if p, ok := irregular[low[len(prefix):]]; ok {
				done = prefix + p
				break
			}
		}
	}
	if done == "" {
		stem := low[:len(low)-3]
		switch {
		case strings.HasSuffix(stem, "y") && !strings.ContainsAny(stem[len(stem)-2:len(stem)-1], "aeiou"):
			done = stem[:len(stem)-1] + "ied"
		case strings.HasSuffix(stem, "e"):
			done = stem + "d"
		default:
			done = stem + "ed"
		}
	}
	if word[0] >= 'A' && word[0] <= 'Z' {
		done = strings.ToUpper(done[:1]) + done[1:]
	}
	return done, true
}

// PastTense: "Clarifying the task" -> "Clarified the task", a reasoning step's title once the step is over.
func PastTense(title string) string {
	words := strings.Split(title, " ")
	first, ok := past(words[0])
	if !ok {
		return title
	}
	words[0] = first
	for i := 1; i < len(words)-1; i++ {
		if words[i] == "and" || words[i] == "or" {
			if joined, ok := past(words[i+1]); ok {
				words[i+1] = joined
			}
		}
	}
	return strings.Join(words, " ")
}

// Duration as people read it: "42s", "3m 05s", "1h 02m".
func Duration(d time.Duration) string {
	s := int(math.Round(d.Seconds()))
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh %02dm", s/3600, s/60%60)
}

// CostText is the session's cost, "" while it is not known.
func CostText(a *agent.Agent, long bool) string {
	m := a.Meta
	if !m.CostKnown || m.InputTokens == 0 {
		return ""
	}
	if m.Auth == "chatgpt" {
		if long {
			return fmt.Sprintf("≈$%.2f at API prices", m.CostUSD)
		}
		return fmt.Sprintf("≈$%.2f", m.CostUSD)
	}
	return fmt.Sprintf("$%.2f", m.CostUSD)
}

// StatusText is the model, effort, context and session totals in one line.
func StatusText(a *agent.Agent) string {
	m, cfg := a.Meta, a.Cfg
	cached := ""
	if m.InputTokens > 0 {
		cached = fmt.Sprintf(" (%.0f%% cached)", 100*float64(m.CachedTokens)/float64(m.InputTokens))
	}
	cost := ""
	if c := CostText(a, true); c != "" {
		cost = " · " + c
	}
	used := session.Kfmt(float64(m.LastContextTokens))
	if w := jx.Int(cfg["context_window"]); w > 0 {
		used = fmt.Sprintf("%s/%s (%.0f%%)", used, session.Kfmt(float64(w)),
			100*float64(m.LastContextTokens)/float64(w))
	}
	return fmt.Sprintf("%v · %v · context %s · session in %s%s out %s%s", cfg["model"], jx.Text(cfg["reasoning_effort"]),
		used, session.Kfmt(float64(m.InputTokens)), cached, session.Kfmt(float64(m.OutputTokens)), cost)
}

// ContextShare is the share of the context window the last request used; ok is false before the first one.
func ContextShare(a *agent.Agent) (float64, bool) {
	w, used := jx.Int(a.Cfg["context_window"]), a.Meta.LastContextTokens
	if w <= 0 || used <= 0 {
		return 0, false
	}
	return math.Min(1, float64(used)/float64(w)), true
}
