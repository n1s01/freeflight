package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	m := &model{opts: Options{Cwd: cwd}, s: s, width: 90, height: 30}
	m.in = newInput(s)
	if err := m.open(d, false, nil); err != nil {
		t.Fatal(err)
	}
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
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

func screen(m *model) []string {
	lines := strings.Split(m.View(), "\n")
	for i := range lines {
		lines[i] = xansi.Strip(lines[i])
	}
	return lines
}

func TestScreenKeepsTheInputAtTheBottom(t *testing.T) {
	m := newTestModel(t)
	lines := screen(m)
	if len(lines) != 30 {
		t.Fatalf("%d lines, want the whole screen", len(lines))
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
	if !strings.Contains(text, "/model") || !strings.Contains(text, "/mouse") {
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
