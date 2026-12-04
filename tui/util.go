package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func renderHint(key, desc string) string {
	return keycapStyle.Render(key) + " " + desc
}

func renderFooterHints(maxWidth int, hints ...string) string {
	innerWidth := maxWidth - footerBarStyle.GetHorizontalFrameSize()
	if maxWidth <= 0 || innerWidth <= 0 {
		return footerBarStyle.Render(hints...)
	}

	var lines []string
	var current string
	currentWidth := 0
	for _, h := range hints {
		hw := lipgloss.Width(h)
		if current == "" {
			current = h
			currentWidth = hw
			continue
		}
		if currentWidth+1+hw <= innerWidth {
			current += " " + h
			currentWidth += 1 + hw
		} else {
			lines = append(lines, current)
			current = h
			currentWidth = hw
		}
	}
	if current != "" {
		lines = append(lines, current)
	}
	for i, line := range lines {
		if lipgloss.Width(line) > innerWidth {
			lines[i] = ansi.Truncate(line, innerWidth, "")
		}
	}
	return footerBarStyle.Render(strings.Join(lines, "\n"))
}

func modIdx(idx, mod, delta int) int {
	if mod == 0 {
		return 0
	}
	if delta > 0 {
		delta = 1
	}
	if delta < 0 {
		delta = -1
	}

	if idx+delta >= mod {
		return (idx + delta) % mod
	}

	if idx+delta < 0 {
		//
		return mod + delta
	}
	return idx + delta
}
