package tui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	osc52 "github.com/aymanbagabas/go-osc52/v2"
	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
)

// Fullscreen (the default) is the layout of Claude Code's fullscreen mode, OpenCode and Crush: the interface owns
// the screen, the input stays fixed at the bottom, and the conversation scrolls on its own above it, with the
// wheel, PgUp/PgDn or Shift+↑↓. The wheel being the interface's, the terminal cannot select text, so a drag selects
// in the conversation and copies the selection when the button is let go. The terminal gets the conversation back
// in its scrollback when the session ends. "screen": "inline" in config.json keeps the terminal's own scrolling.

const wheelStep = 3

type flashMsg struct{}

// clipboard is where OSC 52 goes: the terminal, by way of stderr, which Bubble Tea does not draw on.
var clipboard io.Writer = os.Stderr

// pane is where the conversation was last drawn, to map the mouse onto its lines.
type pane struct {
	top   int // index of the first line shown
	shown int // lines of the conversation on the screen
	lines []string
}

// selection is a drag over the conversation, in line and cell coordinates.
type selection struct {
	active, moved bool
	from, to      [2]int
}

func (m *model) scrollBy(n int) { m.scroll = max(m.scroll+n, 0) }

// fullView draws the conversation, scrolled, above the bottom area.
func (m *model) fullView(w int, bottom []string) string {
	room := max(m.height-len(bottom), 1)
	lines := m.tr.lines(w)
	total := len(lines)
	if m.scroll > 0 && total > m.seen {
		m.scroll += total - m.seen // what came while scrolled up does not move what is being read
	}
	m.seen = total
	m.scroll = min(m.scroll, max(total-room, 0))
	end := total - m.scroll
	start := max(end-room, 0)
	view := append([]string(nil), lines[start:end]...)
	m.pane = pane{top: start, shown: len(view), lines: lines}
	m.highlight(view, start)
	if pad := room - len(view); pad > 0 {
		view = append(view, make([]string, pad)...)
	}
	if m.scroll > 0 {
		hint := m.s.Accent.Render(fmt.Sprintf(" ↓ %d more lines · pgdn or esc ", m.scroll))
		view[len(view)-1] = strings.Repeat(" ", max(w-xansi.StringWidth(hint), 0)) + hint
	}
	return strings.Join(append(view, bottom...), "\n")
}

// ordered is the selection from its first cell to its last.
func (s selection) ordered() ([2]int, [2]int) {
	a, b := s.from, s.to
	if b[0] < a[0] || (b[0] == a[0] && b[1] < a[1]) {
		a, b = b, a
	}
	return a, b
}

// span is the part of line i the selection covers, in cells; ok is false outside it.
func (s selection) span(i, width int) (int, int, bool) {
	a, b := s.ordered()
	if !s.moved || i < a[0] || i > b[0] {
		return 0, 0, false
	}
	from, to := 0, width
	if i == a[0] {
		from = a[1]
	}
	if i == b[0] {
		to = b[1] + 1
	}
	return min(from, width), min(to, width), from < to
}

// highlight shows the selection in reverse video over the visible lines.
func (m *model) highlight(view []string, start int) {
	if !m.sel.active && !m.sel.moved {
		return
	}
	for j := range view {
		plain := xansi.Strip(view[j])
		width := xansi.StringWidth(plain)
		from, to, ok := m.sel.span(start+j, width)
		if !ok {
			continue
		}
		view[j] = xansi.Cut(plain, 0, from) + "\x1b[7m" + xansi.Cut(plain, from, to) + "\x1b[27m" +
			xansi.Cut(plain, to, width)
	}
}

// selected is the text of the selection, without the trailing blanks the drawing pads lines with.
func (m *model) selected() string {
	a, b := m.sel.ordered()
	var out []string
	for i := a[0]; i <= b[0] && i < len(m.pane.lines); i++ {
		plain := xansi.Strip(m.pane.lines[i])
		from, to, ok := m.sel.span(i, xansi.StringWidth(plain))
		if !ok {
			out = append(out, "")
			continue
		}
		out = append(out, strings.TrimRight(xansi.Cut(plain, from, to), " "))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func (m *model) mouse(msg tea.MouseMsg) tea.Cmd {
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		m.scrollBy(wheelStep)
		return nil
	case tea.MouseButtonWheelDown:
		m.scrollBy(-wheelStep)
		return nil
	}
	at := func() ([2]int, bool) {
		row := min(max(msg.Y, 0), max(m.pane.shown-1, 0))
		return [2]int{m.pane.top + row, max(msg.X, 0)}, msg.Y < m.pane.shown
	}
	switch msg.Action {
	case tea.MouseActionPress:
		if msg.Button != tea.MouseButtonLeft {
			return nil
		}
		p, inside := at()
		m.sel = selection{active: inside, from: p, to: p}
	case tea.MouseActionMotion:
		if m.sel.active {
			p, _ := at()
			m.sel.to, m.sel.moved = p, true
			// dragging past an edge scrolls, so a selection can be longer than the screen
			if msg.Y <= 0 {
				m.scrollBy(1)
			} else if msg.Y >= m.pane.shown {
				m.scrollBy(-1)
			}
		}
	case tea.MouseActionRelease:
		if m.sel.active && m.sel.moved {
			if text := m.selected(); text != "" {
				_, _ = osc52.New(text).WriteTo(clipboard)
				m.flash, m.flashAt = fmt.Sprintf("Copied %d characters", len([]rune(text))), time.Now()
				m.sel = selection{}
				// one more frame once the word is due to go
				return tea.Tick(3*time.Second+50*time.Millisecond, func(time.Time) tea.Msg { return flashMsg{} })
			}
		}
		m.sel = selection{}
	}
	return nil
}
