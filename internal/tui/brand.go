package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/lucasb-eyer/go-colorful"
	"github.com/n1s01/freeflight/internal/ui"
)

// The mark: the script f of the logo as one thin stroke in braille cells, the sunset spectrum running along it
// from the left tip, up over the loop, down the stem and out to the right tip.
var mark = []string{
	"   ⢰⠋⢳",
	"   ⢸ ⡼",
	"   ⣼⠞⠁",
	"⣠⠴⠚⣇⣠⠤⠖⠒⠂",
	" ⡴⢋⡇",
	" ⢧⡼",
}

// how far along the stroke each cell is: 0 the left tip, z the right one
var along = []string{
	"   eca",
	"   g 7",
	"   i55",
	"123wwxyzz",
	" tvv",
	" ro",
}

const markWidth = 9
const scale = "0123456789abcdefghijklmnopqrstuvwxyz"

var spectra = map[string][]string{
	"dark":  {"#FFC42E", "#FF8A2A", "#FF4A4A", "#FF4D8D", "#D43DD0", "#7A4DFF", "#3A78FF", "#22C3F3"},
	"light": {"#D49400", "#E86A0C", "#EC3B3B", "#EC3A7C", "#C232BE", "#6B3FF2", "#2F6BF0", "#0FA3D6"},
}

func ramp(stops []string, at float64) string {
	pos := at * float64(len(stops)-1)
	i := min(int(pos), len(stops)-2)
	a, _ := colorful.Hex(stops[i])
	b, _ := colorful.Hex(stops[i+1])
	return a.BlendLab(b, pos-float64(i)).Clamped().Hex()
}

func markRows(p ui.Palette) []string {
	stops := spectra[p.Name]
	if stops == nil {
		stops = spectra["dark"]
	}
	rows := make([]string, len(mark))
	for r, cells := range mark {
		var b strings.Builder
		at := []rune(along[r])
		for i, ch := range []rune(cells) {
			if ch == ' ' {
				b.WriteRune(' ')
				continue
			}
			k := strings.IndexRune(scale, at[i])
			color := ramp(stops, float64(k)/float64(len(scale)-1))
			b.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(string(ch)))
		}
		rows[r] = b.String() + strings.Repeat(" ", markWidth-len([]rune(cells)))
	}
	return rows
}

// banner is the welcome: the mark with the name, the slogan and what this session is beside it.
func banner(s ui.Styles, version string, lines []string, width int) string {
	beside := append([]string{"", s.Bold.Render("Freeflight") + s.Dim.Render(" v"+version),
		s.Italic.Render("Let the model fly free!"), ""}, lines...)
	if width < markWidth+30 {
		out := make([]string, 0, len(beside))
		for _, l := range beside[1:] {
			out = append(out, " "+l)
		}
		return strings.Join(out, "\n")
	}
	rows := markRows(s.P)
	n := max(len(rows), len(beside))
	out := make([]string, n)
	for i := 0; i < n; i++ {
		left := strings.Repeat(" ", markWidth)
		if i < len(rows) {
			left = rows[i]
		}
		right := ""
		if i < len(beside) {
			right = ui.Fit(beside[i], max(width-markWidth-6, 10))
		}
		out[i] = strings.TrimRight(" "+left+"   "+right, " ")
	}
	return strings.Join(out, "\n")
}
