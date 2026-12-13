package tui

import (
	"fmt"
	"os"
	"strings"
	"sync"

	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
)

// The interface draws inline, as Claude Code and Qwen Code do: a block that is finished is printed once into the
// terminal's own scrollback, where the terminal scrolls, selects and keeps it, and only the live part under it (the
// reply being written, a running command, the input) is redrawn. What changes the look of finished blocks (ctrl+o,
// a new width, a theme) clears the terminal and prints them again.

// clearTerminal clears the screen and the scrollback, then homes the cursor; clearScreen leaves the scrollback.
const (
	clearTerminal = "\x1b[H\x1b[2J\x1b[3J"
	clearScreen   = "\x1b[H\x1b[2J"
)

// printer hands text to the program to print above the live part. Commands of Bubble Tea run concurrently, so
// tea.Println from two updates could land out of order; one goroutine sending everything keeps the order.
type printer struct {
	mu   sync.Mutex
	q    []printItem
	wake chan struct{}
	p    *tea.Program
	log  []string // without a program (tests): what would have been printed
}

type printItem struct {
	text string
	quit bool
}

func newPrinter() *printer { return &printer{wake: make(chan struct{}, 1)} }

func (pr *printer) push(it printItem) {
	if pr.p == nil {
		if !it.quit {
			pr.log = append(pr.log, it.text)
		}
		return
	}
	pr.mu.Lock()
	pr.q = append(pr.q, it)
	pr.mu.Unlock()
	select {
	case pr.wake <- struct{}{}:
	default:
	}
}

func (pr *printer) print(text string) { pr.push(printItem{text: text}) }

// run delivers the queue to the program until done is closed.
func (pr *printer) run(done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-pr.wake:
		}
		for {
			pr.mu.Lock()
			if len(pr.q) == 0 {
				pr.mu.Unlock()
				break
			}
			it := pr.q[0]
			pr.q = pr.q[1:]
			pr.mu.Unlock()
			if it.quit {
				pr.p.Send(tea.QuitMsg{})
			} else {
				pr.p.Send(tea.Println(it.text)())
			}
		}
	}
}

// leftover prints what the program ended before printing, straight to the terminal.
func (pr *printer) leftover() {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	for _, it := range pr.q {
		if !it.quit {
			fmt.Fprintln(os.Stdout, it.text)
		}
	}
	pr.q = nil
}

// finished: a block that will not change again (until a redraw of everything).
func finished(b *block) bool { return !b.open && !(b.kind == bTool && !b.done) }

// commit prints the finished blocks at the top of the live part into the scrollback.
func (m *model) commit() {
	if m.full || !m.sized || m.quitting {
		return
	}
	if out := m.take(false); len(out) > 0 || m.clearNext != "" {
		m.commitText(out)
	}
}

func (m *model) commitText(out []string) {
	text := strings.Join(out, "\n")
	if m.clearNext != "" {
		text, m.clearNext, m.rows = m.clearNext+text, "", 0
	}
	if m.rows < m.height {
		w := max(m.width, 1)
		for _, l := range out {
			m.rows += max(1, (xansi.StringWidth(l)+w-1)/w)
		}
	}
	m.pr.print(text)
}

// take renders the blocks that can go to the scrollback (all of them with force) and counts them as printed.
func (m *model) take(force bool) []string {
	t, w := m.tr, max(m.width, 20)
	var out []string
	add := func(ls []string) {
		if len(ls) == 0 {
			return
		}
		if t.printed {
			out = append(out, "")
		}
		t.printed = true
		out = append(out, ls...)
	}
	for t.flushed < len(t.blocks) && (force || finished(t.blocks[t.flushed])) {
		add(t.render(t.blocks[t.flushed], w))
		t.flushed++
	}
	if !force && t.flushed < len(t.blocks) {
		if piece := m.splitLong(w); piece != nil {
			add(t.render(piece, w))
		}
	}
	return out
}

// splitLong: a reply longer than the room above the input would lose its top while it streams, so its finished
// paragraphs go to the scrollback as a block of their own, and the rest goes on streaming.
func (m *model) splitLong(w int) *block {
	t := m.tr
	b := t.blocks[t.flushed]
	if b.kind != bText || !b.open {
		return nil
	}
	room := m.height - len(m.bottom(w)) - 1
	if len(m.liveLines(w)) <= room {
		return nil
	}
	cut := stablePrefix(b.text)
	if cut == 0 {
		return nil
	}
	piece := &block{kind: bText, text: b.text[:cut], cont: b.cont, dirty: true}
	b.text, b.cont, b.stableLen, b.stableLines, b.dirty = b.text[cut:], true, 0, nil, true
	t.blocks = append(t.blocks[:t.flushed], append([]*block{piece}, t.blocks[t.flushed:]...)...)
	t.flushed++
	return piece
}

// liveLines are the blocks not printed yet, as they look now.
func (m *model) liveLines(w int) []string {
	t := m.tr
	var out []string
	sep := t.printed
	for _, b := range t.blocks[t.flushed:] {
		ls := t.render(b, w)
		if len(ls) == 0 {
			continue
		}
		if sep {
			out = append(out, "")
		}
		sep = true
		out = append(out, ls...)
	}
	return out
}

// redraw clears the terminal and prints every finished block again, as they now look (fullscreen: draws them anew).
func (m *model) redraw() {
	t := m.tr
	for _, b := range t.blocks {
		b.dirty = true
	}
	if len(t.blocks) > 0 && t.blocks[0].kind == bBanner {
		t.blocks[0].text = m.bannerText()
	}
	if m.full {
		return
	}
	t.flushed, t.printed, m.clearNext = 0, false, clearTerminal
}
