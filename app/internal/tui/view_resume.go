package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/terminaltext"
	"github.com/charmbracelet/x/ansi"
)

// Size the picker from the terminal, never from the number of matches.
// The transcript above it keeps the same viewport while changing tabs.
func renderSessionsModal(m *tuiModel, width int) string {
	s := &m.modals.sessions
	limit := m.overlayMaxRows
	if !m.layoutReady && limit == 0 {
		limit = 14
	}
	limit = max(1, min(14, limit))
	pad := 0
	if limit >= 9 {
		pad = 1
	}
	inner := max(1, width-4)
	height := limit - 2*pad
	list := &s.sessionList
	all := s.all
	// Keep the old rows painted until the requested tab is ready. Key events
	// still target the new list, so Enter cannot open an old row.
	if s.cancel != nil && s.other.loaded {
		list = &s.other
		all = !all
	}
	lines := make([]string, 0, height)
	if height >= 2 {
		lines = append(lines, sessionHeader(s, inner))
	}
	if height >= 5 {
		search := ""
		if s.filter != "" {
			search = " / " + cleanToolInline(terminaltext.Sanitize(s.filter))
		}
		lines = append(lines, styleTextPrimary().Render(ansi.Truncate(search, inner, "…")))
	}
	footer := min(2, max(0, height-2))
	rows := min(8, height-len(lines)-footer)
	start := max(0, list.index-rows+1)
	now := time.Now()
	for i := start; i < start+rows; i++ {
		line := ""
		if i < len(list.filtered) {
			item := list.filtered[i]
			active := item.ID == m.sessionID && (!all || item.Workspace == m.workspace)
			line = sessionRow(item, inner, i == list.index, active, all, now)
		} else if i == 0 && s.cancel == nil && s.notice == "" {
			text := "No sessions"
			if s.filter != "" {
				text = "No matches"
			}
			line = styleTextMuted().Render(ansi.Truncate(text, inner, "…"))
		}
		lines = append(lines, line)
	}
	detail := ""
	if all && list.index >= 0 && list.index < len(list.filtered) {
		detail = sessionPath(list.filtered[list.index].Workspace, inner)
	}
	if footer == 2 {
		lines = append(lines, styleTextMuted().Render(detail))
	}
	hint := "← → switch    Enter resume    Esc close"
	switch {
	case s.confirmDelete:
		hint = "Delete session?  y to confirm · Esc cancel"
	case s.notice != "":
		hint = cleanToolInline(terminaltext.Sanitize(s.notice))
	case s.cancel != nil && !s.other.loaded:
		hint = "Loading"
	case s.skipped > 0:
		hint = fmt.Sprintf("%d unreadable workspace(s)", s.skipped)
	case s.deleteMode:
		hint = "Enter delete    Esc close"
	case s.readOnly:
		hint = "← → switch · type filter · Esc close"
	case inner < 18:
		hint = "← →  Enter  Esc"
	case inner < 39:
		hint = "← →   Enter   Esc"
	}
	if footer > 0 || s.confirmDelete || s.notice != "" {
		if footer == 0 {
			lines = lines[:len(lines)-1]
		}
		style := styleTextMuted()
		if s.confirmDelete || s.notice != "" {
			style = style.Foreground(lipgloss.Color(activeTheme().WarningAmber))
		}
		lines = append(lines, style.Render(ansi.Truncate(hint, inner, "…")))
	}
	return renderCardSurface(panelCardStyle(width).Width(width).Padding(pad, 2), strings.Join(lines, "\n"))
}

func sessionHeader(s *sessionsModalState, width int) string {
	accent := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(activeTheme().AccentBlue))
	if s.deleteMode {
		return accent.Render("Delete session")
	}
	tab := func(label string, active bool) string {
		if active {
			return accent.Underline(true).Render(label)
		}
		return styleTextMuted().Render(label)
	}
	title := tab("Current", !s.all) + "   " + tab("All", s.all)
	if width >= 26 {
		heading := "Resume"
		if s.readOnly {
			heading = "Sessions"
		}
		title = styleTextPrimary().Bold(true).Render(heading) + "    " + title
	}
	count := strconv.Itoa(len(s.filtered))
	if gap := width - lipgloss.Width(title) - len(count); gap > 1 && s.loaded {
		title += strings.Repeat(" ", gap) + styleTextMuted().Render(count)
	}
	return ansi.Truncate(title, width, "…")
}

func sessionRow(s core.Session, width int, selected, active, all bool, now time.Time) string {
	marker := " "
	if selected {
		marker = "›"
	}
	if active {
		marker += "• "
	} else {
		marker += "  "
	}
	age := sessionAge(now.Sub(s.UpdatedAt))
	age = strings.Repeat(" ", max(0, 4-lipgloss.Width(age))) + age
	titleWidth := width - 5 - lipgloss.Width(age)
	dir := ""
	if all && width >= 40 {
		dir = resumeColumn(filepath.Base(s.Workspace), min(24, width/4))
		titleWidth -= lipgloss.Width(dir) + 2
		dir += "  "
	}
	title := s.Title
	if strings.TrimSpace(title) == "" {
		title = fmt.Sprintf("%.12s", s.ID)
	}
	if s.RequiresRebind {
		title = "[rebind] " + title
	}
	text := marker + resumeColumn(title, titleWidth) + "  "
	if selected {
		return styleSelectedRow().Render(text + dir + age)
	}
	return styleTextPrimary().Render(text) + styleTextMuted().Render(dir+age)
}

func resumeColumn(value string, width int) string {
	value = sanitizeAndTruncateLine(cleanToolInline(value), width)
	return value + strings.Repeat(" ", max(0, width-lipgloss.Width(value)))
}

func sessionAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", d/time.Hour)
	default:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
}

func sessionPath(path string, width int) string {
	sep := string(filepath.Separator)
	if home, err := os.UserHomeDir(); err == nil && (path == home || strings.HasPrefix(path, home+sep)) {
		path = "~" + strings.TrimPrefix(path, home)
	}
	path = strings.ReplaceAll(terminaltext.Sanitize(path), "\n", " ")
	if lipgloss.Width(path) <= width {
		return path
	}
	prefix := "…" + sep
	if strings.HasPrefix(path, "~"+sep) {
		prefix = "~" + sep + prefix
	}
	base := filepath.Base(path)
	if lipgloss.Width(prefix+base) > width {
		return ansi.Truncate(base, width, "…")
	}
	return prefix + base
}
