// Package ui turns what the agent does into lines for a terminal: the thread of a turn, replies as Markdown, runs
// of shell commands summed up, and the status texts. The headless run (-p) and the interactive interface share it.
package ui

import (
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// Palette is the colour of each role. Green, red and amber mean ok, error and warning and nothing else; what a
// person acts on is violet; the shell's `$` is pink; the rest is ink on paper, in greys.
type Palette struct {
	Name                                                                string
	Accent, Text, Dim, Rule, OK, Err, Warn, Code, Shell, Band, Add, Del string
}

var Palettes = map[string]Palette{
	"dark": {Name: "dark", Accent: "#A48BFF", Text: "#F5F5F2", Dim: "#9C9CA1", Rule: "#55555C", OK: "#5CC98B",
		Err: "#FF6B6B", Warn: "#F2B84B", Code: "#8FB6FF", Shell: "#FF4D8D", Band: "#26262B", Add: "#7EE2A8",
		Del: "#FFA8B4"},
	"light": {Name: "light", Accent: "#6B3FF2", Text: "#0B0B0C", Dim: "#66666B", Rule: "#B4B4AE", OK: "#1A7F37",
		Err: "#CF222E", Warn: "#8F5F00", Code: "#2A5FD1", Shell: "#D92A5E", Band: "#E9E9E4", Add: "#1A7F37",
		Del: "#CF222E"},
}

// Detect picks the palette: the setting ("dark", "light"), else the terminal's background.
func Detect(setting any) Palette {
	if s, ok := setting.(string); ok {
		if p, ok := Palettes[s]; ok {
			return p
		}
	}
	if v := os.Getenv("COLORFGBG"); v != "" {
		parts := strings.Split(v, ";")
		if last := parts[len(parts)-1]; last == "7" || last == "15" {
			return Palettes["light"]
		}
	}
	if !termenv.NewOutput(os.Stderr).HasDarkBackground() {
		return Palettes["light"]
	}
	return Palettes["dark"]
}

// Styles are the palette as lipgloss styles.
type Styles struct {
	P                                                           Palette
	Accent, Bold, Dim, Rule, OK, Err, Warn, Shell, Band, Italic lipgloss.Style
	AccentBold                                                  lipgloss.Style
}

// NewStyles makes the styles of p, rendered for r (nil: standard output).
func NewStyles(p Palette, r *lipgloss.Renderer) Styles {
	if r == nil {
		r = lipgloss.DefaultRenderer()
	}
	c := func(hex string) lipgloss.Style { return r.NewStyle().Foreground(lipgloss.Color(hex)) }
	return Styles{P: p, Accent: c(p.Accent), Bold: r.NewStyle().Bold(true), Dim: c(p.Dim), Rule: c(p.Rule),
		OK: c(p.OK), Err: c(p.Err), Warn: c(p.Warn), Shell: c(p.Shell),
		Band: r.NewStyle().Background(lipgloss.Color(p.Band)).Bold(true), Italic: c(p.Dim).Italic(true),
		AccentBold: c(p.Accent).Bold(true)}
}
