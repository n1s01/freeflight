package tui

import (
	"os"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestPickerFiltersAndPicks(t *testing.T) {
	p := newPicker("Pick", "", [][2]string{{"gpt-6.1-sol", "ChatGPT"}, {"glm-5.3", "OpenCode Go"},
		{"kimi-k3", "OpenCode Go"}}, true)
	for _, r := range "open k" {
		p.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if len(p.shown) != 1 || p.rows[p.shown[0]][0] != "kimi-k3" {
		t.Fatalf("shown %v", p.shown)
	}
	if i, done := p.key(tea.KeyMsg{Type: tea.KeyEnter}); !done || i != 2 {
		t.Fatalf("picked %d %v", i, done)
	}
	if _, done := p.key(tea.KeyMsg{Type: tea.KeyEsc}); !done {
		t.Fatal("esc backs out")
	}
}

func TestCommandNamesIncludeAliases(t *testing.T) {
	names := map[string]bool{}
	for _, n := range CommandNames() {
		names[n] = true
	}
	for _, want := range []string{"/model", "/undo", "/exit", "/branch"} {
		if !names[want] {
			t.Fatalf("no %s", want)
		}
	}
}

func TestTailOfSkipsTheCommandLine(t *testing.T) {
	path := t.TempDir() + "/out"
	if err := writeFile(path, "$ make\nbuilding\r50%\r100%\ndone\n"); err != nil {
		t.Fatal(err)
	}
	got := tailOf(path, "make", 4)
	if len(got) != 2 || got[0] != "100%" || got[1] != "done" {
		t.Fatalf("%q", got)
	}
}

func writeFile(path, text string) error { return os.WriteFile(path, []byte(text), 0o644) }
