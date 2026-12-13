package tui

import (
	"fmt"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/ui"
)

// picker is a list to choose from: typing filters it, up and down move, Enter picks, Esc backs out.
type picker struct {
	title, subtitle string
	rows            [][2]string
	filterable      bool
	filter          string
	shown           []int
	at              int
	room            int // rows drawn at once
	onPick          func(i int) tea.Cmd
}

func newPicker(title, subtitle string, rows [][2]string, filterable bool) *picker {
	p := &picker{title: title, subtitle: subtitle, rows: rows, filterable: filterable, room: 10}
	p.refilter()
	return p
}

func (p *picker) refilter() {
	p.shown = p.shown[:0]
	words := strings.Fields(strings.ToLower(p.filter))
	for i, r := range p.rows {
		hay := strings.ToLower(r[0] + " " + r[1])
		keep := true
		for _, w := range words {
			keep = keep && strings.Contains(hay, w)
		}
		if keep {
			p.shown = append(p.shown, i)
		}
	}
	if p.at >= len(p.shown) {
		p.at = max(len(p.shown)-1, 0)
	}
}

// key handles a key; done is true once something was picked (i >= 0) or the person backed out (i < 0).
func (p *picker) key(msg tea.KeyMsg) (i int, done bool) {
	switch msg.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		return -1, true
	case tea.KeyEnter:
		if len(p.shown) == 0 {
			return -1, false
		}
		return p.shown[p.at], true
	case tea.KeyUp, tea.KeyCtrlP:
		if p.at > 0 {
			p.at--
		}
	case tea.KeyDown, tea.KeyCtrlN, tea.KeyTab:
		if p.at < len(p.shown)-1 {
			p.at++
		}
	case tea.KeyBackspace:
		if p.filterable && p.filter != "" {
			r := []rune(p.filter)
			p.filter = string(r[:len(r)-1])
			p.refilter()
		}
	case tea.KeyRunes, tea.KeySpace:
		if p.filterable {
			p.filter += string(msg.Runes)
			if msg.Type == tea.KeySpace {
				p.filter += " "
			}
			p.refilter()
		} else if s := string(msg.Runes); len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
			if n := int(s[0] - '1'); n < len(p.shown) {
				return p.shown[n], true
			}
		}
	}
	return -1, false
}

func (p *picker) view(s ui.Styles, width int) string {
	var b strings.Builder
	b.WriteString(s.Bold.Render(" "+p.title) + "\n")
	for _, line := range strings.Split(p.subtitle, "\n") {
		if line != "" {
			b.WriteString(s.Dim.Render(" "+ui.Fit(line, width-2)) + "\n")
		}
	}
	if p.filterable {
		b.WriteString(s.Accent.Render(" › ") + p.filter + s.Dim.Render("▏ type to filter") + "\n")
	}
	start := 0
	if p.at >= p.room {
		start = p.at - p.room + 1
	}
	for k := start; k < len(p.shown) && k < start+p.room; k++ {
		r := p.rows[p.shown[k]]
		mark, name := "   ", r[0]
		if k == p.at {
			mark, name = s.Accent.Render(" ❯ "), s.AccentBold.Render(r[0])
		}
		about := ""
		if r[1] != "" {
			about = "  " + s.Dim.Render(ui.Fit(r[1], max(width-xansi.StringWidth(r[0])-8, 10)))
		}
		b.WriteString(mark + name + about + "\n")
	}
	if len(p.shown) == 0 {
		b.WriteString(s.Dim.Render("   nothing matches") + "\n")
	} else if len(p.shown) > p.room {
		b.WriteString(s.Dim.Render(fmt.Sprintf("   %d of %d", p.at+1, len(p.shown))) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// selectModel is a program of its own that only picks: before the session starts (trust, resume).
type selectModel struct {
	p      *picker
	s      ui.Styles
	width  int
	picked int
	done   bool
}

func (m *selectModel) Init() tea.Cmd { return nil }

func (m *selectModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
	case tea.KeyMsg:
		if i, done := m.p.key(msg); done {
			m.picked, m.done = i, true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *selectModel) View() string {
	if m.done {
		return ""
	}
	return m.p.view(m.s, max(m.width, 40)) + "\n"
}

// Select asks the person to pick one of rows (name, description); ok is false when they backed out.
func Select(title, subtitle string, rows [][2]string) (int, bool) {
	s := ui.NewStyles(ui.Detect(session.LoadSettings()["theme"]), lipgloss.NewRenderer(os.Stdout))
	m := &selectModel{p: newPicker(title, subtitle, rows, len(rows) > 9), s: s, picked: -1}
	if _, err := tea.NewProgram(m, tea.WithOutput(os.Stdout)).Run(); err != nil {
		return -1, false
	}
	return m.picked, m.picked >= 0
}

// SessionRows are sessions as rows of a picker: the title, then when and how far it got.
func SessionRows(list []session.Info) [][2]string {
	rows := make([][2]string, 0, len(list))
	for _, in := range list {
		title := in.Title
		if title == "" {
			title = "(untitled)"
		}
		rows = append(rows, [2]string{ui.Fit(strings.ReplaceAll(title, "\n", " "), 60),
			fmt.Sprintf("%s · %d turns · %s", ago(in.Asked), in.Turns, in.ID)})
	}
	return rows
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("2006-01-02")
}
