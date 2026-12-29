// Package tui is the interactive fleet and message-thread cockpit for cp3.
package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// PaletteSource selects where theme colours come from.
type PaletteSource string

const (
	PaletteAuto     PaletteSource = "auto"
	PaletteTerminal PaletteSource = "terminal"
	PaletteDark     PaletteSource = "dark"
	PaletteLight    PaletteSource = "light"
)

// Palette holds the semantic colour slots resolved from Omarchy or built-ins.
type Palette struct {
	Accent     lipgloss.Color
	Background lipgloss.Color
	Foreground lipgloss.Color
	Muted      lipgloss.Color
	Red        lipgloss.Color
	Green      lipgloss.Color
	Yellow     lipgloss.Color
	Blue       lipgloss.Color
	Magenta    lipgloss.Color
	Cyan       lipgloss.Color
	Orange     lipgloss.Color
}

var builtinPalettes = map[PaletteSource]Palette{
	PaletteTerminal: {
		Accent: "4", Background: "", Foreground: "", Muted: "8",
		Red: "1", Green: "2", Yellow: "3", Blue: "4",
		Magenta: "5", Cyan: "6", Orange: "11",
	},
	PaletteDark: {
		Accent: "#89B4FA", Background: "#1E1E2E", Foreground: "#CDD6F4", Muted: "#45475A",
		Red: "#F38BA8", Green: "#A6E3A1", Yellow: "#F9E2AF", Blue: "#89B4FA",
		Magenta: "#CBA6F7", Cyan: "#94E2D5", Orange: "#FAB387",
	},
	PaletteLight: {
		Accent: "#1E66F5", Background: "#EFF1F5", Foreground: "#4C4F69", Muted: "#CCD0DA",
		Red: "#D20F39", Green: "#40A02B", Yellow: "#DF8E1D", Blue: "#1E66F5",
		Magenta: "#8839EF", Cyan: "#179299", Orange: "#FE640B",
	},
}

const themeExecTimeout = 500 * time.Millisecond

var themeColorQuery = func(slot string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), themeExecTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "omarchy-theme-color", slot).Output()
	hex := strings.TrimSpace(string(out))
	return hex, err == nil && hex != ""
}

func omarchyAvailable() bool {
	_, err := exec.LookPath("omarchy-theme-color")
	return err == nil
}

// LoadPalette resolves source against Omarchy ("auto") or built-in palettes.
func LoadPalette(source PaletteSource) Palette {
	if p, ok := builtinPalettes[source]; ok {
		return p
	}
	base := builtinPalettes[PaletteDark]
	if !omarchyAvailable() {
		return builtinPalettes[PaletteTerminal]
	}
	slot := func(name string, fallback lipgloss.Color) lipgloss.Color {
		if hex, ok := themeColorQuery(name); ok {
			return lipgloss.Color(hex)
		}
		return fallback
	}
	return Palette{
		Accent:     slot("accent", base.Accent),
		Background: slot("background", base.Background),
		Foreground: slot("foreground", base.Foreground),
		Muted:      slot("muted", base.Muted),
		Red:        slot("red", base.Red),
		Green:      slot("green", base.Green),
		Yellow:     slot("yellow", base.Yellow),
		Blue:       slot("blue", base.Blue),
		Magenta:    slot("magenta", base.Magenta),
		Cyan:       slot("cyan", base.Cyan),
		Orange:     slot("orange", base.Orange),
	}
}

// ThemeStamp changes whenever Omarchy's active theme changes.
func ThemeStamp() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	p := filepath.Join(home, ".config", "omarchy", "current", "theme.name")
	if b, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(b))
	}
	if fi, err := os.Stat(filepath.Join(home, ".config", "omarchy", "current", "theme")); err == nil {
		return fi.ModTime().String()
	}
	return ""
}

// Styles bundles lipgloss styles derived from a Palette.
type Styles struct {
	Palette    Palette
	Brand      lipgloss.Style
	Header     lipgloss.Style
	Muted      lipgloss.Style
	Name       lipgloss.Style
	Cursor     lipgloss.Style
	Up         lipgloss.Style
	Down       lipgloss.Style
	Working    lipgloss.Style
	Blocked    lipgloss.Style
	Warn       lipgloss.Style
	Claude     lipgloss.Style
	Pi         lipgloss.Style
	OtherRun   lipgloss.Style
	TabActive  lipgloss.Style
	TabIdle    lipgloss.Style
	Border     lipgloss.Style
	SelectedBG lipgloss.Color
}

// NewStyles constructs Styles from p.
func NewStyles(p Palette) Styles {
	return Styles{
		Palette:    p,
		Brand:      lipgloss.NewStyle().Foreground(p.Accent).Bold(true),
		Header:     lipgloss.NewStyle().Foreground(p.Foreground).Faint(true).Bold(true),
		Muted:      lipgloss.NewStyle().Foreground(p.Foreground).Faint(true),
		Name:       lipgloss.NewStyle().Foreground(p.Foreground).Bold(true),
		Cursor:     lipgloss.NewStyle().Foreground(p.Accent).Bold(true),
		Up:         lipgloss.NewStyle().Foreground(p.Green),
		Down:       lipgloss.NewStyle().Foreground(p.Foreground).Faint(true),
		Working:    lipgloss.NewStyle().Foreground(p.Cyan),
		Blocked:    lipgloss.NewStyle().Foreground(p.Red).Bold(true),
		Warn:       lipgloss.NewStyle().Foreground(p.Yellow),
		Claude:     lipgloss.NewStyle().Foreground(p.Orange),
		Pi:         lipgloss.NewStyle().Foreground(p.Blue),
		OtherRun:   lipgloss.NewStyle().Foreground(p.Magenta),
		TabActive:  lipgloss.NewStyle().Foreground(p.Accent).Bold(true),
		TabIdle:    lipgloss.NewStyle().Foreground(p.Foreground).Faint(true),
		Border:     lipgloss.NewStyle().Foreground(p.Muted),
		SelectedBG: p.Muted,
	}
}

// SelectRow applies a full-row selection highlight that survives inner SGR resets.
func (s Styles) SelectRow(row string) string {
	if s.SelectedBG == "" {
		return lipgloss.NewStyle().Reverse(true).Render(row)
	}
	probe := lipgloss.NewStyle().Background(s.SelectedBG).Render("X")
	idx := strings.IndexByte(probe, 'X')
	if idx <= 0 {
		return row
	}
	bgSeq := probe[:idx]
	return bgSeq + strings.ReplaceAll(row, "\x1b[0m", "\x1b[0m"+bgSeq) + "\x1b[0m"
}
