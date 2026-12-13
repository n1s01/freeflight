package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/ui"
)

type menuItem struct {
	kind  string // command or file
	value string // what goes into the input
	about string
}

func lastToken(v string) (string, int) {
	i := strings.LastIndexAny(v, " \n\t")
	return v[i+1:], i + 1
}

// menuItems are the suggestions for what is being typed: commands after "/", files after "@".
func (m *model) menuItems() []menuItem {
	v := m.in.Value()
	if v == "" || v == m.menuShut {
		return nil
	}
	var out []menuItem
	if strings.HasPrefix(v, "/") && !strings.ContainsAny(v, " \n") {
		var later []menuItem
		for _, c := range m.allCommands() {
			switch {
			case strings.HasPrefix(c[0], v):
				out = append(out, menuItem{"command", c[0], c[1]})
			case len(v) > 2 && strings.Contains(c[0], v[1:]):
				later = append(later, menuItem{"command", c[0], c[1]})
			}
		}
		out = append(out, later...)
	} else if tok, _ := lastToken(v); strings.HasPrefix(tok, "@") {
		q := strings.ToLower(tok[1:])
		type hit struct {
			path  string
			score int
		}
		var hits []hit
		for _, f := range m.files {
			low := strings.ToLower(f)
			i := strings.Index(low, q)
			if i < 0 {
				continue
			}
			score := i + len(f)
			if base := strings.LastIndex(low, "/") + 1; strings.HasPrefix(low[base:], q) {
				score -= 1000
			}
			hits = append(hits, hit{f, score})
		}
		sort.SliceStable(hits, func(a, b int) bool { return hits[a].score < hits[b].score })
		for i, h := range hits {
			if i == 8 {
				break
			}
			out = append(out, menuItem{"file", h.path, ""})
		}
	}
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func (m *model) applyMenu(it menuItem) {
	v := m.in.Value()
	if it.kind == "command" {
		m.in.SetValue(it.value + " ")
	} else {
		_, at := lastToken(v)
		m.in.SetValue(v[:at] + "@" + it.value + " ")
	}
	m.in.CursorEnd()
	m.menuAt = 0
	m.resize()
}

// ---- view ---------------------------------------------------------------------------------------------------- //

func (m *model) View() string {
	if m.quitting {
		return ""
	}
	w := max(m.width, 30)
	bottom := m.bottom(w)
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
	view := lines[start:end]
	if pad := room - len(view); pad > 0 {
		view = append(view, make([]string, pad)...)
	}
	if m.scroll > 0 {
		hint := m.s.Accent.Render(fmt.Sprintf(" ↓ %d more lines · pgdn or esc ", m.scroll))
		view[len(view)-1] = strings.Repeat(" ", max(w-xansi.StringWidth(hint), 0)) + hint
	}
	return strings.Join(append(view, bottom...), "\n")
}

// bottom is everything under the conversation, as lines.
func (m *model) bottom(w int) []string {
	var out []string
	out = append(out, m.statusRow(w))
	if m.busy {
		for _, q := range m.a.PendingTexts() {
			out = append(out, m.s.Dim.Render("  ⎿  queued: "+ui.Fit(strings.ReplaceAll(q, "\n", " "), w-16)))
		}
	}
	if m.picker != nil {
		out = append(out, m.s.Rule.Render(strings.Repeat("─", w)))
		out = append(out, strings.Split(m.picker.view(m.s, w), "\n")...)
		out = append(out, m.s.Dim.Render("  ↑↓ to move · enter to pick · esc to cancel"))
		return out
	}
	bash := strings.HasPrefix(m.in.Value(), "!")
	ruleStyle, prompt := m.s.Rule, m.s.Bold.Render("❯ ")
	if bash {
		ruleStyle, prompt = m.s.Shell, m.s.Shell.Bold(true).Render("! ")
	}
	rule := ruleStyle.Render(strings.Repeat("─", w))
	out = append(out, rule)
	for i, l := range strings.Split(m.in.View(), "\n") {
		lead := "  "
		if i == 0 {
			lead = prompt
		}
		out = append(out, lead+l)
	}
	out = append(out, rule)
	if items := m.menuItems(); len(items) > 0 {
		at := min(m.menuAt, len(items)-1)
		for i, it := range items {
			name := it.value
			if it.kind == "file" {
				name = "@" + name
			}
			name = ui.Fit(name, max(w/2, 20))
			line := fmt.Sprintf("  %-22s %s", name, it.about)
			if i == at {
				out = append(out, m.s.AccentBold.Render(ui.Fit(line, w-1)))
			} else {
				out = append(out, m.s.Dim.Render(ui.Fit(line, w-1)))
			}
		}
		return out
	}
	if m.help {
		return append(out, m.shortcuts(w)...)
	}
	return append(out, m.footer(w))
}

func (m *model) statusRow(w int) string {
	right := ""
	if f := m.foot; f.effort != "" {
		mark := effortMarks[f.effort]
		if mark == "" {
			mark = "◑"
		}
		right = m.s.Dim.Render(mark+" "+f.effort) + m.s.Rule.Render(" · shift+tab")
	}
	left := ""
	switch {
	case m.busy:
		left = m.activityText(w - xansi.StringWidth(right) - 2)
	case m.work != "":
		glyph := spinnerGlyphs[m.tr.frame%len(spinnerGlyphs)]
		left = m.s.Accent.Render(glyph+" "+m.work+"…") + m.s.Dim.Render(" (esc does not stop it)")
	}
	gap := w - xansi.StringWidth(left) - xansi.StringWidth(right) - 1
	if gap < 1 {
		return left
	}
	return left + strings.Repeat(" ", gap) + right
}

func (m *model) activityText(room int) string {
	act := m.act
	took := time.Since(m.t0)
	doing := "Thinking"
	switch {
	case act.retrying != "":
		if left := int(time.Until(act.retryAt).Seconds() + 0.999); left > 0 {
			doing = fmt.Sprintf("Retrying in %ds · %s", left, act.retrying)
		} else {
			doing = "Retrying · " + act.retrying
		}
	case act.phase == "tool":
		doing = "Running"
	case act.phase == "compacting":
		doing = "Compacting the context"
	case act.phase == "thinking" && !act.heard && time.Since(act.since) > ui.WaitNote:
		doing = "Waiting for the model"
	case act.title != "":
		doing = act.title
	case act.phase == "writing":
		doing = "Writing"
	}
	glyph := spinnerGlyphs[m.tr.frame%len(spinnerGlyphs)]
	parts := []string{ui.Duration(took)}
	if act.streamed > 0 {
		parts = append(parts, "↓ "+session.Kfmt(float64(act.streamed)/4)+" tokens")
	}
	parts = append(parts, "esc to interrupt")
	tail := " (" + strings.Join(parts, " · ") + ")"
	head := glyph + " " + ui.Fit(doing+"…", max(room-xansi.StringWidth(tail)-2, 10))
	return m.s.Accent.Render(head) + m.s.Dim.Render(tail)
}

func (m *model) footer(w int) string {
	f := m.foot
	left := "  ? for shortcuts"
	if !m.quitArm.IsZero() && time.Since(m.quitArm) < 2*time.Second {
		left = "  Press Ctrl-C again to exit"
	} else if m.tr.expanded {
		left = "  ctrl+o to collapse"
	}
	parts := []string{f.model}
	if f.service != "" {
		parts = append(parts, f.service)
	}
	if f.known {
		parts = append(parts, fmt.Sprintf("%.0f%% context", 100*f.share))
	}
	if f.cost != "" {
		parts = append(parts, f.cost)
	}
	right := strings.Join(parts, " · ") + " "
	gap := w - xansi.StringWidth(left) - xansi.StringWidth(right)
	if gap < 2 {
		return m.s.Dim.Render(ui.Fit(left, w-1))
	}
	rightStyled := m.s.Dim.Render(right)
	if f.known && f.share >= 0.85 {
		rightStyled = m.s.Warn.Render(right)
	}
	return m.s.Dim.Render(left) + strings.Repeat(" ", gap) + rightStyled
}

var shortcutRows = [][2][2]string{
	{{"! for bash mode", ""}, {"ctrl+o to expand details", ""}},
	{{"/ for commands", ""}, {"shift+tab to change effort", ""}},
	{{"@ for file paths", ""}, {"alt+enter or \\⏎ for a new line", ""}},
	{{"esc to interrupt", ""}, {"pgup/pgdn or wheel to scroll", ""}},
	{{"ctrl+c twice to exit", ""}, {"↑↓ for history", ""}},
}

func (m *model) shortcuts(w int) []string {
	var out []string
	col := max(w/2-2, 20)
	for _, r := range shortcutRows {
		out = append(out, m.s.Dim.Render(fmt.Sprintf("  %-*s%s", col, r[0][0], r[1][0])))
	}
	return out
}
