package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/n1s01/freeflight/internal/opencode"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/ui"
)

// fakeModel answers the first request with a bash call and the next with a Markdown reply.
func fakeModel(t *testing.T) string {
	var mu sync.Mutex
	n := 0
	usage := M{"input_tokens": 1000, "output_tokens": 10, "input_tokens_details": M{"cached_tokens": 400}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		var events []M
		if k%2 == 1 {
			args, _ := json.Marshal(M{"command": "printf 'a\\nb\\nc\\nd\\ne\\nf\\n'"})
			events = []M{
				{"type": "response.reasoning_summary_text.delta", "delta": "**Listing files**\n\nLook."},
				{"type": "response.output_item.done", "output_index": 0, "item": M{"type": "function_call",
					"call_id": fmt.Sprint("c", k), "name": "bash", "arguments": string(args)}}}
		} else {
			text := "Here is a **list**:\n\n- one\n- two\n\nDone."
			events = []M{{"type": "response.output_text.delta", "delta": text},
				{"type": "response.output_item.done", "output_index": 0, "item": M{"type": "message",
					"role": "assistant", "content": []any{M{"type": "output_text", "text": text}}}}}
		}
		events = append(events, M{"type": "response.completed", "response": M{"status": "completed",
			"usage": usage, "model": "m"}})
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			raw, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], raw)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func newTestModel(t *testing.T) *model {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FREEFLIGHT_HOME", home)
	t.Setenv("FAKE_KEY", "k")
	settings := M{"api_base": fakeModel(t), "provider": "openai-responses", "auth": "api_key",
		"api_key_env": "FAKE_KEY", "model": "fake-model", "session_titles": "off"}
	raw, _ := json.Marshal(settings)
	_ = os.WriteFile(filepath.Join(home, "config.json"), raw, 0o600)
	cwd := t.TempDir()
	d, err := session.Create(cwd, session.CreateOptions{Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	s := ui.NewStyles(ui.Palettes["dark"], nil)
	m := &model{opts: Options{Cwd: cwd}, s: s, width: 90, height: 30, pr: newPrinter()}
	m.in = newInput(s)
	if err := m.open(d, false, nil); err != nil {
		t.Fatal(err)
	}
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	m.pr.log = nil
	m.redraw() // as at the start: a clear screen
	m.commit()
	return m
}

// run sends text as typed and plays the turn to its end, events and all, as the program would.
func run(t *testing.T, m *model, text string) {
	t.Helper()
	var events []eventMsg
	m.a.Observer = func(kind string, data M) { events = append(events, eventMsg{kind: kind, data: data}) }
	cmd := m.send(text)
	for _, msg := range drain(cmd) {
		if _, ok := msg.(turnMsg); ok {
			for _, e := range events {
				m.Update(e)
			}
		}
		m.Update(msg)
	}
}

// drain runs a command and the batches in it, keeping what they return except ticks.
func drain(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		var out []tea.Msg
		for _, c := range msg {
			out = append(out, drain(c)...)
		}
		return out
	case tickMsg, nil:
		return nil
	default:
		return []tea.Msg{msg}
	}
}

// scrollback is what the terminal keeps above the live part: the printed blocks since it was last cleared.
func scrollback(m *model) []string {
	var hist []string
	for _, p := range m.pr.log {
		if i := strings.LastIndex(p, clearTerminal); i >= 0 {
			hist, p = nil, p[i+len(clearTerminal):]
		}
		hist = append(hist, strings.Split(p, "\n")...)
	}
	return hist
}

// screen is the terminal as a whole: the scrollback, then the live part.
func screen(m *model) []string {
	lines := append(scrollback(m), strings.Split(m.View(), "\n")...)
	for i := range lines {
		lines[i] = xansi.Strip(lines[i])
	}
	return lines
}

func TestScreenKeepsTheInputAtTheBottom(t *testing.T) {
	m := newTestModel(t)
	lines := screen(m)
	// a fresh screen: the banner printed at the top, the live part filling the rest down to the bottom edge
	if len(lines) != 30 {
		t.Fatalf("%d lines on a 30-line screen", len(lines))
	}
	run(t, m, "list them")
	if live := strings.Count(m.View(), "\n") + 1; live > 8 {
		t.Fatalf("with the screen full the live part takes %d lines; the rest belongs to the scrollback", live)
	}
	if !strings.HasPrefix(lines[len(lines)-3], "❯ ") || !strings.HasPrefix(lines[len(lines)-2], "───") ||
		!strings.Contains(lines[len(lines)-1], "? for shortcuts") {
		t.Fatalf("bottom:\n%s", strings.Join(lines[len(lines)-5:], "\n"))
	}
	if !strings.Contains(strings.Join(lines, "\n"), "Freeflight") {
		t.Fatal("no banner")
	}
}

func TestTurnShowsToolAndReply(t *testing.T) {
	m := newTestModel(t)
	run(t, m, "list them")
	text := strings.Join(screen(m), "\n")
	for _, want := range []string{"> list them", "⏺ Bash(printf", "⎿  a", "… +2 lines (ctrl+o to expand)",
		"⏺ Here is a list:", "• one", "Done."} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q on the screen:\n%s", want, text)
		}
	}
	if testing.Verbose() {
		fmt.Println(text)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	if !strings.Contains(strings.Join(screen(m), "\n"), "⎿  a\n     b\n     c\n     d\n     e\n     f") {
		t.Fatalf("ctrl+o shows the whole output:\n%s", strings.Join(screen(m), "\n"))
	}
}

func TestSlashMenuCompletesCommands(t *testing.T) {
	m := newTestModel(t)
	for _, r := range "/mo" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	text := strings.Join(screen(m), "\n")
	if !strings.Contains(text, "/model") || !strings.Contains(text, "/memory") {
		t.Fatalf("menu:\n%s", text)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.in.Value() != "/model " {
		t.Fatalf("tab completed to %q", m.in.Value())
	}
}

func TestCommandsAnswerUnderTheirEcho(t *testing.T) {
	m := newTestModel(t)
	run(t, m, "/cost")
	text := strings.Join(screen(m), "\n")
	if !strings.Contains(text, "> /cost") || !strings.Contains(text, "⎿  Model calls") {
		t.Fatalf("screen:\n%s", text)
	}
	run(t, m, "/nonsense")
	if !strings.Contains(strings.Join(screen(m), "\n"), "Unknown command /nonsense") {
		t.Fatal("unknown command not said")
	}
}

func TestShiftTabCyclesEffort(t *testing.T) {
	m := newTestModel(t)
	before := m.a.Cfg["reasoning_effort"]
	m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	if levels := session.ModelEfforts(m.a.Cfg, "fake-model"); len(levels) > 1 && m.a.Cfg["reasoning_effort"] == before {
		t.Fatalf("effort stayed %v (levels %v)", before, levels)
	}
}

func TestStablePrefixKeepsOpenFences(t *testing.T) {
	text := "para one\n\n```go\nx := 1\n\ny := 2\n"
	if got := stablePrefix(text); got != len("para one\n\n") {
		t.Fatalf("cut at %d", got)
	}
}

func TestUsageShowsTheOpenCodeAllowance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/go/v1/usage" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "{}", 404)
			return
		}
		_, _ = io.WriteString(w, `{"usage":{"rolling":{"status":"ok","percent":42,"resetsAt":"2099-01-01T00:00:00Z"},`+
			`"weekly":{"status":"ok","percent":3,"resetsAt":"2099-01-01T00:00:00Z"},`+
			`"monthly":{"status":"ok","percent":1,"resetsAt":"2099-01-01T00:00:00Z"}}}`)
	}))
	defer srv.Close()
	m := newTestModel(t)
	t.Setenv("FREEFLIGHT_OPENCODE_BASE", srv.URL+"/go")
	t.Setenv(opencode.KeyEnv, "k")
	m.a.Cfg["auth"] = opencode.Auth
	run(t, m, "/usage")
	text := strings.Join(screen(m), "\n")
	if !strings.Contains(text, "5-hour") || !strings.Contains(text, "42% used") {
		t.Fatalf("screen:\n%s", text)
	}
}

func TestFinishedBlocksGoToTheScrollback(t *testing.T) {
	m := newTestModel(t)
	run(t, m, "list them")
	hist := xansi.Strip(strings.Join(scrollback(m), "\n"))
	for _, want := range []string{"Freeflight", "> list them", "⏺ Bash(printf", "⏺ Here is a list:"} {
		if !strings.Contains(hist, want) {
			t.Fatalf("scrollback lacks %q:\n%s", want, hist)
		}
	}
	if live := xansi.Strip(m.View()); strings.Contains(live, "Here is a list") || !strings.Contains(live, "❯ ") {
		t.Fatalf("live part:\n%s", live)
	}
	if strings.Count(hist, "> list them") != 1 {
		t.Fatal("a block was printed twice")
	}
}

func TestRedrawClearsAndPrintsAgain(t *testing.T) {
	m := newTestModel(t)
	run(t, m, "list them")
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	last := m.pr.log[len(m.pr.log)-1]
	if !strings.HasPrefix(last, clearTerminal) || !strings.Contains(xansi.Strip(last), "     f") {
		t.Fatalf("ctrl+o did not print everything again, expanded:\n%q", last)
	}
	n := len(m.pr.log)
	m.Update(tea.WindowSizeMsg{Width: 70, Height: 30})
	m.Update(resizeMsg(m.resizes - 1))
	if len(m.pr.log) != n {
		t.Fatal("an outdated resize redrew")
	}
	m.Update(resizeMsg(m.resizes))
	if len(m.pr.log) != n+1 || !strings.HasPrefix(m.pr.log[n], clearTerminal) {
		t.Fatal("a new width did not redraw")
	}
	for _, l := range strings.Split(xansi.Strip(m.pr.log[n]), "\n") {
		if xansi.StringWidth(l) > 70 {
			t.Fatalf("line wider than the new width: %q", l)
		}
	}
}

func TestLongReplyFlowsIntoTheScrollback(t *testing.T) {
	m := newTestModel(t)
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	b := m.tr.add(&block{kind: bText, open: true})
	for i := 0; i < 12; i++ {
		b.text += fmt.Sprintf("paragraph %d\n\n", i)
		m.Update(eventMsg{kind: "noop"})
	}
	b.text += "still writ"
	m.Update(eventMsg{kind: "noop"})
	hist := xansi.Strip(strings.Join(scrollback(m), "\n"))
	if !strings.Contains(hist, "⏺ paragraph 0") || !b.cont || !b.open {
		t.Fatalf("scrollback:\n%s", hist)
	}
	if live := strings.Count(m.View(), "\n") + 1; live > 12 {
		t.Fatalf("live part of %d lines on a 12-line screen", live)
	}
	m.tr.closeOpen()
	m.Update(eventMsg{kind: "noop"})
	all := xansi.Strip(strings.Join(scrollback(m), "\n"))
	if !strings.Contains(all, "  still writ") || strings.Count(all, "⏺") != 1 {
		t.Fatalf("the rest of the reply:\n%s", all)
	}
	for i := 0; i < 12; i++ {
		if n := len(regexp.MustCompile(fmt.Sprintf(`paragraph %d\b`, i)).FindAllString(all, -1)); n != 1 {
			t.Fatalf("paragraph %d printed %d times:\n%s", i, n, all)
		}
	}
}

func TestQuitPrintsWhatIsLeft(t *testing.T) {
	m := newTestModel(t)
	m.tr.add(&block{kind: bText, text: "half a reply", open: true})
	m.Update(eventMsg{kind: "noop"})
	m.quit()
	if !strings.Contains(xansi.Strip(strings.Join(scrollback(m), "\n")), "half a reply") || m.View() != "" {
		t.Fatal("quitting lost the live part")
	}
}

func newFullModel(t *testing.T) *model {
	m := newTestModel(t)
	clipboard = io.Discard
	m.full, m.pr.log = true, nil
	return m
}

func TestFullscreenKeepsTheInputFixedWhileTheConversationScrolls(t *testing.T) {
	m := newFullModel(t)
	run(t, m, "list them")
	for i := 0; i < 30; i++ {
		m.info(fmt.Sprintf("line %02d", i))
	}
	before := screen(m)
	if len(before) != 30 || len(m.pr.log) != 0 {
		t.Fatalf("%d lines, %d printed: fullscreen draws everything itself", len(before), len(m.pr.log))
	}
	bottom := strings.Join(before[len(before)-4:], "\n")
	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
	after := screen(m)
	if strings.Join(after[len(after)-4:], "\n") != bottom {
		t.Fatalf("the input moved:\n%s", strings.Join(after, "\n"))
	}
	if after[0] == before[0] || !strings.Contains(strings.Join(after, "\n"), "6 more lines") {
		t.Fatalf("the wheel did not scroll:\n%s", strings.Join(after, "\n"))
	}
	m.info("new while scrolled up")
	if !strings.Contains(strings.Join(screen(m), "\n"), "more lines") || m.scroll == 0 {
		t.Fatal("new output pulled the view down while reading")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.scroll != 0 || !strings.Contains(strings.Join(screen(m), "\n"), "new while scrolled up") {
		t.Fatal("esc did not go back to the newest")
	}
}

func TestDragSelectsAndCopies(t *testing.T) {
	m := newFullModel(t)
	m.info("alpha beta\ngamma delta")
	lines := screen(m)
	row := -1
	for i, l := range lines {
		if strings.Contains(l, "alpha beta") {
			row = i
		}
	}
	if row < 0 {
		t.Fatalf("no line to select:\n%s", strings.Join(lines, "\n"))
	}
	col := xansi.StringWidth(lines[row][:strings.Index(lines[row], "beta")]) // cells, not bytes
	m.Update(tea.MouseMsg{X: col, Y: row, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m.Update(tea.MouseMsg{X: 9, Y: row + 1, Button: tea.MouseButtonLeft, Action: tea.MouseActionMotion})
	m.View()
	if got := m.selected(); got != "beta\n     gamma" {
		t.Fatalf("selected %q", got)
	}
	if !strings.Contains(m.View(), "\x1b[7m") {
		t.Fatal("the selection is not shown")
	}
	m.Update(tea.MouseMsg{X: 9, Y: row + 1, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
	if !strings.Contains(strings.Join(screen(m), "\n"), "Copied 15 characters") {
		t.Fatalf("no copy notice:\n%s", strings.Join(screen(m), "\n"))
	}
}

func TestResumeGoesBackToAnEarlierConversation(t *testing.T) {
	m := newFullModel(t)
	run(t, m, "list them")
	first := m.dir
	run(t, m, "/clear")
	if m.dir == first {
		t.Fatal("/clear kept the session")
	}
	if text := strings.Join(screen(m), "\n"); !strings.Contains(text, "1 earlier conversation here · /resume") {
		t.Fatalf("no hint in the banner:\n%s", text)
	}
	run(t, m, "/resume")
	if m.picker == nil || !strings.Contains(strings.Join(screen(m), "\n"), "list them") {
		t.Fatalf("no list:\n%s", strings.Join(screen(m), "\n"))
	}
	for _, msg := range drain(m.key(tea.KeyMsg{Type: tea.KeyEnter})) {
		m.Update(msg)
	}
	text := strings.Join(screen(m), "\n")
	if m.dir != first || !strings.Contains(text, "> list them") || !strings.Contains(text, "Here is a list") {
		t.Fatalf("not resumed (%s):\n%s", m.dir, text)
	}
	// the conversation left by /clear has no message, so it is not offered
	run(t, m, "/sessions all")
	if m.picker != nil || !strings.Contains(strings.Join(screen(m), "\n"), "No earlier conversation yet.") {
		t.Fatal("/sessions all offered an empty conversation")
	}
}
