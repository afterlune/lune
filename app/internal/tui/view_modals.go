package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/logcmd"
	"github.com/afterlune/lune/app/internal/terminaltext"
	"github.com/charmbracelet/x/ansi"
)

// renderStepTrack renders a horizontal dot-and-dash slider track matching /effort.
func renderStepTrack(count, selected int, activeColor string, innerWidth int) string {
	if count <= 0 {
		return ""
	}
	selected = clamp(selected, 0, count-1)
	th := activeTheme()
	active := lipgloss.NewStyle().Foreground(lipgloss.Color(activeColor)).Bold(true)
	inactive := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted))
	dashCount := 1
	if count > 1 {
		dashCount = max(1, min(4, (max(8, innerWidth)-count)/(count-1)))
	}
	dashes := strings.Repeat("─", dashCount)
	var b strings.Builder
	for i := range count {
		if i > 0 {
			if i <= selected {
				b.WriteString(active.Render(dashes))
			} else {
				b.WriteString(inactive.Render(dashes))
			}
		}
		if i == selected {
			b.WriteString(active.Render("●"))
		} else {
			b.WriteString(inactive.Render("○"))
		}
	}
	return b.String()
}

// renderLabeledTrack renders a horizontal segmented selector like
// "● auto ──── ○ dark ──── ○ light" and falls back to renderStepTrack when narrow.
func renderLabeledTrack(labels []string, selected int, activeColor string, innerWidth int) string {
	if len(labels) == 0 {
		return ""
	}
	selected = clamp(selected, 0, len(labels)-1)
	plainLen := 0
	for _, lbl := range labels {
		plainLen += 2 + lipgloss.Width(lbl) // "● " + label
	}
	gaps := max(0, len(labels)-1)
	sep := " ── "
	if gaps > 0 && plainLen+gaps*lipgloss.Width(sep) > innerWidth {
		sep = " ─ "
		if plainLen+gaps*lipgloss.Width(sep) > innerWidth {
			sep = " "
		}
	}
	if plainLen+gaps*lipgloss.Width(sep) > innerWidth {
		return renderStepTrack(len(labels), selected, activeColor, innerWidth)
	}
	th := activeTheme()
	active := lipgloss.NewStyle().Foreground(lipgloss.Color(activeColor)).Bold(true)
	inactive := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted))
	var b strings.Builder
	for i, lbl := range labels {
		if i > 0 {
			if i <= selected && sep != " " {
				b.WriteString(active.Render(sep))
			} else {
				b.WriteString(inactive.Render(sep))
			}
		}
		if i == selected {
			b.WriteString(active.Render("● " + lbl))
		} else {
			b.WriteString(inactive.Render("○ " + lbl))
		}
	}
	return b.String()
}

func permissionModeColor(mode core.PermissionMode, th Theme) string {
	switch mode {
	case core.PermissionReadOnly:
		return th.SuccessGreen
	case core.PermissionFullAccess:
		return th.WarningAmber
	default:
		return th.AccentBlue
	}
}

func permissionModeDescription(mode core.PermissionMode) string {
	switch mode {
	case core.PermissionReadOnly:
		return "Enforced read-only isolation; writes and mutating commands are blocked."
	case core.PermissionFullAccess:
		return "Allow current-user access without workspace write prompts."
	default:
		return "Edit workspace files; ask before network access or external edits."
	}
}

func renderThemePicker(m *tuiModel, width int) string {
	th := activeTheme()
	cardStyle := panelCardStyle(width)
	inner := max(20, width-4)
	p := m.modals.theme
	selected := clamp(p.Selected, 0, len(themeModes)-1)
	labels := make([]string, len(themeModes))
	for i, mode := range themeModes {
		labels[i] = string(mode)
	}
	track := renderLabeledTrack(labels, selected, th.AccentBlue, inner)
	mode := themeModes[selected]
	status := lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render(string(mode))
	if mode == p.Original {
		status += styleTextMuted().Render(" · current")
	} else if p.Original != "" {
		status += styleTextMuted().Render(" · current " + string(p.Original))
	}
	desc := styleTextMuted().Render(ansi.Wrap(themeModeDescription(mode), inner, " "))
	hint := styleTextMuted().Render(ansi.Wrap("←→ preview · 1–3 apply · Enter apply · Esc cancel", inner, " "))
	content := strings.Join([]string{
		styleTextPrimary().Bold(true).Render("Theme"),
		"",
		track,
		status,
		desc,
		"",
		hint,
	}, "\n")
	return renderCardSurface(cardStyle, content)
}

func renderModelPicker(m *tuiModel, width int) string {
	return m.modals.model.render("Model", width, m.modelVisibleRows())
}

func renderPermissionPicker(m *tuiModel, width int) string {
	th := activeTheme()
	cardStyle := panelCardStyle(width)
	inner := max(20, width-4)
	p := m.modals.permission
	labels := make([]string, len(permissionModes))
	for i, mode := range permissionModes {
		labels[i] = string(mode)
	}
	lines := []string{styleTextPrimary().Bold(true).Render("Permission mode"), ""}
	trackWidth := max(10, inner-10)
	for i, name := range []string{"Normal", "Plan"} {
		focused := (i == 1) == p.Plan
		idx := p.Other
		if focused {
			idx = p.Selected
		}
		idx = clamp(idx, 0, len(permissionModes)-1)
		mode := permissionModes[idx]
		color := permissionModeColor(mode, th)
		marker := "  "
		rowLabel := fmt.Sprintf("%-6s", name)
		if focused {
			marker = "› "
			rowLabel = styleTextPrimary().Bold(true).Render(rowLabel)
		} else {
			rowLabel = styleTextMuted().Render(rowLabel)
		}
		track := renderLabeledTrack(labels, idx, color, trackWidth)
		if lipgloss.Width(marker+name+"  "+ansi.Strip(track)) > inner {
			track = lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Bold(focused).Render("‹ " + string(mode) + " ›")
		}
		lines = append(lines, marker+rowLabel+"  "+track)
	}
	activeMode := permissionModes[clamp(p.Selected, 0, len(permissionModes)-1)]
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap(permissionModeDescription(activeMode), inner, " ")))
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap("↑↓/Tab row · ←→ slide · 1–3 jump · Enter save · Esc cancel", inner, " ")))
	return renderCardSurface(cardStyle, strings.Join(lines, "\n"))
}

func renderMCPServerPicker(m *tuiModel, width int) string {
	th := activeTheme()
	cardStyle := panelCardStyle(width)
	inner := max(20, width-4)
	p := m.modals.mcp.picker
	title := "MCP Servers"
	if p.Action != "" {
		title = map[string]string{"enable": "Enable MCP server", "disable": "Disable MCP server", "auth": "Authorize MCP server"}[p.Action]
	}
	lines := []string{styleTextPrimary().Bold(true).Render(title)}
	count := p.itemCount()
	visible := 8
	start := 0
	if p.Selected >= visible {
		start = p.Selected - visible + 1
	}
	end := min(count, start+visible)
	for i := start; i < end; i++ {
		if i < len(p.Servers) {
			s := p.Servers[i]
			dot := styleTextMuted().Render("○")
			stateLabel := "off"
			if s.Enabled && s.Connected {
				dot = lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Render("●")
				stateLabel = fmt.Sprintf("%d tools", s.ToolCount)
			} else if s.Enabled {
				dot = lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render("◐")
				stateLabel = "connecting"
				if s.LastError != "" {
					stateLabel = "error"
				}
			}
			rowText := fmt.Sprintf("%s  %s · %s", s.Name, s.Transport, stateLabel)
			if i == p.Selected {
				plain := sanitizeAndTruncateLine("› "+rowText, inner)
				lines = append(lines, styleSelectedRow().Render(plain+strings.Repeat(" ", max(0, inner-lipgloss.Width(plain)))))
			} else {
				clipped := sanitizeAndTruncateLine(rowText, max(8, inner-4))
				lines = append(lines, "  "+dot+" "+styleTextPrimary().Render(clipped))
			}
		} else {
			name := sanitizeAndTruncateLine(p.Names[i], max(10, inner-4))
			if i == p.Selected {
				lines = append(lines, styleSelectedRow().Render("› "+name))
			} else {
				lines = append(lines, "  "+name)
			}
		}
	}
	if p.Action == "" && p.Selected >= 0 && p.Selected < len(p.Servers) {
		s := p.Servers[p.Selected]
		target := s.Endpoint
		if target == "" {
			target = s.Command
		}
		if target != "" {
			lines = append(lines, "", styleTextMuted().Render(sanitizeAndTruncateLine("Target: "+target, inner)))
		}
		if s.LastError != "" {
			lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render(sanitizeAndTruncateLine("Error: "+s.LastError, inner)))
		} else if s.OverrideImplementation == "builtin" {
			lines = append(lines, styleTextMuted().Render(sanitizeAndTruncateLine("Using built-in tools", inner)))
		} else if s.OverrideImplementation == "mcp" {
			lines = append(lines, styleTextMuted().Render(sanitizeAndTruncateLine("MCP tool overrides active", inner)))
		}
	}
	if p.Notice != "" {
		lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render(sanitizeAndTruncateLine(p.Notice, inner)))
	}
	hint := "↑↓ select · Enter confirm · Esc cancel"
	if p.Action == "" {
		if m.taskBusy() {
			hint = "↑↓ select · r refresh · Esc close (task running)"
		} else {
			hint = "↑↓ select · Enter/Space toggle · a auth · r refresh · Esc close"
		}
	}
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
	return renderCardSurface(cardStyle, strings.Join(lines, "\n"))
}

func renderProcessPicker(m *tuiModel, width int) string {
	th := activeTheme()
	cardStyle := panelCardStyle(width)
	inner := max(20, width-4)
	p := &m.modals.process

	if p.viewingLogs {
		statusColor := th.TextMuted
		if p.logCommand.Status.Active() {
			statusColor = th.AccentBlue
		} else if p.logCommand.ExitCode != nil && *p.logCommand.ExitCode != 0 {
			statusColor = th.FailureRed
		} else {
			statusColor = th.SuccessGreen
		}
		badge := lipgloss.NewStyle().Foreground(lipgloss.Color(statusColor)).Bold(true).Render(fmt.Sprintf("[%s]", p.logCommand.Status))
		titleLeft := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(th.AccentBlue)).Render(fmt.Sprintf("Logs [%s]", p.logDisplayID)) + " " + badge
		visible := m.processLogVisibleLines()
		totalLines := len(p.logLines)
		maxScroll := max(0, totalLines-visible)
		scrollY := clamp(p.logScroll, 0, maxScroll)
		scrollInfo := styleTextMuted().Render("0 lines")
		if totalLines > 0 {
			scrollInfo = styleTextMuted().Render(fmt.Sprintf("Lines %d-%d of %d", scrollY+1, min(totalLines, scrollY+visible), totalLines))
		}
		gap := max(1, inner-lipgloss.Width(titleLeft)-lipgloss.Width(scrollInfo))
		lines := []string{
			titleLeft + strings.Repeat(" ", gap) + scrollInfo,
			styleTextMuted().Render(sanitizeAndTruncateLine(p.logCommand.Command, inner)),
			"",
		}
		if totalLines == 0 {
			lines = append(lines, "  "+styleTextMuted().Italic(true).Render("(no output)"))
		} else {
			endIdx := min(totalLines, scrollY+visible)
			numW := max(2, len(strconv.Itoa(totalLines)))
			for i := scrollY; i < endIdx; i++ {
				num := styleTextMuted().Render(fmt.Sprintf("%*d │ ", numW, i+1))
				text := sanitizeAndTruncateLine(p.logLines[i], max(8, inner-numW-3))
				lines = append(lines, num+styleTextPrimary().Render(text))
			}
		}
		lines = append(lines, "")
		if m.input.copyFeedback != "" && time.Now().Before(m.input.copyFeedbackExpiresAt) {
			lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Bold(true).Render("✓ "+m.input.copyFeedback))
		} else if p.notice != "" {
			lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render(sanitizeAndTruncateLine(p.notice, inner)))
		} else if p.logNote != "" {
			lines = append(lines, styleTextMuted().Render(sanitizeAndTruncateLine(p.logNote, inner)))
		}
		hint := "↑↓ scroll · r refresh · c copy · x stop · ← back · Esc close"
		if p.singleEntryLogs {
			hint = "↑↓ scroll · r refresh · c copy · x stop · Esc close"
		}
		lines = append(lines, styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
		return renderCardSurface(cardStyle, strings.Join(lines, "\n"))
	}

	title := "Processes"
	switch p.mode {
	case processPickerStop:
		title = "Select process to stop"
	case processPickerLogs:
		title = "Select process logs"
	}
	lines := []string{styleTextPrimary().Bold(true).Render(fmt.Sprintf("%s (%d)", title, len(p.items)))}
	visible := 8
	start := 0
	if p.selected >= visible {
		start = p.selected - visible + 1
	}
	end := min(len(p.items), start+visible)
	labels := logcmd.DisplayIDs(p.items)
	for i := start; i < end; i++ {
		command := p.items[i]
		id := labels[command.ID]
		dot := styleTextMuted().Render("○")
		status := string(command.Status)
		if command.Status.Active() {
			dot = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render("●")
		} else if command.ExitCode != nil && *command.ExitCode != 0 {
			dot = lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Render("✗")
			status = fmt.Sprintf("exit %d", *command.ExitCode)
		} else {
			dot = lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Render("✓")
		}
		age := ""
		if !command.FinishedAt.IsZero() && !command.StartedAt.IsZero() {
			age = " · " + formatDuration(command.FinishedAt.Sub(command.StartedAt))
		} else if !command.StartedAt.IsZero() {
			age = " · " + formatDuration(time.Since(command.StartedAt))
		}
		meta := fmt.Sprintf("[%s] %s%s · ", id, status, age)
		cmdText := sanitizeAndTruncateLine(command.Command, max(8, inner-lipgloss.Width(meta)-4))
		if i == p.selected {
			plain := sanitizeAndTruncateLine("› "+meta+cmdText, inner)
			lines = append(lines, styleSelectedRow().Render(plain+strings.Repeat(" ", max(0, inner-lipgloss.Width(plain)))))
		} else {
			lines = append(lines, "  "+dot+" "+styleTextPrimary().Render(meta+cmdText))
		}
	}
	if p.notice != "" {
		lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render(sanitizeAndTruncateLine(p.notice, inner)))
	}
	hint := "↑↓ select · Enter/→ logs · x stop · X stop all · r refresh · Esc close"
	if p.mode == processPickerStop {
		hint = "↑↓ select · Enter/x stop · → logs · X stop all · r refresh · Esc close"
	}
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
	return renderCardSurface(cardStyle, strings.Join(lines, "\n"))
}

func renderMCPAuthPanel(m *tuiModel, width int) string {
	cardStyle := panelCardStyle(width)
	content := fmt.Sprintf("Authorizing MCP server `%s`\nContinue in browser · Esc cancel", terminaltext.Sanitize(m.modals.mcp.authName))
	return renderCardSurface(cardStyle, content)
}

// renderToolPagerModal renders the dedicated floating pager modal for inspecting full tool output.
func renderToolPagerModal(m *tuiModel, width int) string {
	th := activeTheme()
	cardStyle := panelCardStyle(width)

	indices := m.getToolEntryIndices()
	if len(indices) == 0 {
		return renderCardSurface(cardStyle, styleTextMuted().Render("No tool executions"))
	}

	idx := m.modals.toolPager.index
	if idx < 0 {
		idx = 0
	} else if idx >= len(indices) {
		idx = len(indices) - 1
	}

	entry := m.entries[indices[idx]]
	toolNum := idx + 1
	totalTools := len(indices)

	// Status badge
	var statusBadge string
	if entry.ToolRunning {
		statusBadge = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("[Running]")
	} else if entry.ToolFailed || (entry.ToolExitCode != nil && *entry.ToolExitCode != 0) {
		if entry.ToolExitCode != nil && *entry.ToolExitCode != 0 {
			statusBadge = lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Bold(true).
				Render(fmt.Sprintf("[Failed (exit %d)]", *entry.ToolExitCode))
		} else {
			statusBadge = lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Bold(true).Render("[Failed]")
		}
	} else if isExploreTool(entry.ToolName) {
		statusBadge = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Bold(true).Render("[Explored]")
	} else {
		statusBadge = lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Bold(true).Render("[Ran]")
	}

	// Tool command text
	cmdStr := entry.ToolCommand
	if cmdStr == "" {
		cmdStr = formatToolSummary(entry.ToolName, entry.ToolArgs, m.workspace)
	}
	availWidth := max(20, width-4)
	truncCmd := sanitizeAndTruncateLine(cmdStr, max(10, availWidth-lipgloss.Width(statusBadge)-3))
	cmdStyled := lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render(truncCmd)

	output := entry.ToolOutput
	trimmedOut := strings.TrimRight(output, "\r\n")
	var rawLines []string
	if strings.TrimSpace(trimmedOut) == "" {
		rawLines = []string{}
	} else {
		rawLines = strings.Split(trimmedOut, "\n")
	}
	totalLines := len(rawLines)

	visibleLines := m.toolPagerVisibleLines()
	maxScroll := max(0, totalLines-visibleLines)
	scrollY := m.modals.toolPager.scrollY
	if scrollY > maxScroll {
		scrollY = maxScroll
	}
	if scrollY < 0 {
		scrollY = 0
	}

	// Header line
	titleLeft := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(th.AccentBlue)).
		Render("Tool Output Pager") +
		styleTextMuted().Render(fmt.Sprintf(" (Tool %d of %d)", toolNum, totalTools))

	var scrollInfo string
	if totalLines > 0 {
		endLineNum := min(totalLines, scrollY+visibleLines)
		scrollInfo = styleTextMuted().Render(fmt.Sprintf("Lines %d-%d of %d", scrollY+1, endLineNum, totalLines))
	} else {
		scrollInfo = styleTextMuted().Render("0 lines")
	}

	headerGap := max(1, availWidth-lipgloss.Width(titleLeft)-lipgloss.Width(scrollInfo))
	headerLine := titleLeft + strings.Repeat(" ", headerGap) + scrollInfo

	toolHeaderLine := statusBadge + " " + cmdStyled

	var lines []string
	lines = append(lines, headerLine)
	lines = append(lines, toolHeaderLine)
	lines = append(lines, "")

	if totalLines == 0 {
		lines = append(lines, "  "+styleTextMuted().Italic(true).Render("(no output)"))
	} else {
		endIdx := min(totalLines, scrollY+visibleLines)
		numWidth := len(strconv.Itoa(totalLines))
		if numWidth < 2 {
			numWidth = 2
		}
		for i := scrollY; i < endIdx; i++ {
			lineNumStr := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).
				Render(fmt.Sprintf("%*d │ ", numWidth, i+1))
			maxContentWidth := max(10, availWidth-numWidth-4)
			lineContent := sanitizeAndTruncateLine(rawLines[i], maxContentWidth)
			contentStyled := styleTextPrimary().Render(lineContent)
			lines = append(lines, lineNumStr+contentStyled)
		}
	}

	lines = append(lines, "")

	// Footer hint or copy feedback
	if m.input.copyFeedback != "" && time.Now().Before(m.input.copyFeedbackExpiresAt) {
		mark, color := "✓", th.SuccessGreen
		if m.input.copyFeedbackError {
			mark, color = "!", th.WarningAmber
		}
		lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Bold(true).Render(mark+" "+m.input.copyFeedback))
	} else {
		hint := styleTextMuted().Render("↑↓ scroll · [ ] tool · C copy · Esc close")
		lines = append(lines, hint)
	}

	return renderCardSurface(cardStyle, strings.Join(lines, "\n"))
}

// renderDiffModal renders the floating workspace diff viewer modal.
func renderDiffModal(m *tuiModel, width int) string {
	th := activeTheme()
	cardStyle := lipgloss.NewStyle().
		Background(lipgloss.Color(th.CardBg)).
		Foreground(lipgloss.Color(th.TextPrimary)).
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color(th.Border)).
		Padding(1, 2).
		Width(width)

	if len(m.modals.diff.files) == 0 {
		emptyLine := styleTextMuted().Italic(true).Render("No git changes detected in workspace.")
		hint := styleTextMuted().Render("Esc close")
		return renderCardSurface(cardStyle, emptyLine+"\n\n"+hint)
	}

	idx := m.modals.diff.fileIndex
	if idx < 0 {
		idx = 0
	} else if idx >= len(m.modals.diff.files) {
		idx = len(m.modals.diff.files) - 1
	}

	file := m.modals.diff.files[idx]
	fileNum := idx + 1
	totalFiles := len(m.modals.diff.files)

	availWidth := max(20, width-4)

	// Header line with total workspace stats
	totAdds, totDels := computeDiffStats(m.modals.diff.files)
	title := "Workspace Diff Pager"
	if cur := m.modals.diff.task; cur != nil {
		title = "Task diff"
		if cur.prev != nil {
			title = "‹ " + title
		}
		if cur.next != "" {
			title += " ›"
		}
	}
	titleLeft := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(th.AccentBlue)).
		Render(title) +
		styleTextMuted().Render(fmt.Sprintf(" (File %d of %d · %d files +%d/-%d)", fileNum, totalFiles, totalFiles, totAdds, totDels))

	totalLines := len(file.Lines)
	visibleLines := m.diffModalVisibleLines()
	maxScroll := max(0, totalLines-visibleLines)
	scrollY := m.modals.diff.scrollY
	if scrollY > maxScroll {
		scrollY = maxScroll
	}
	if scrollY < 0 {
		scrollY = 0
	}

	var scrollInfo string
	if totalLines > 0 {
		endLineNum := min(totalLines, scrollY+visibleLines)
		scrollInfo = styleTextMuted().Render(fmt.Sprintf("Lines %d-%d of %d", scrollY+1, endLineNum, totalLines))
	} else {
		scrollInfo = styleTextMuted().Render("0 lines")
	}

	headerGap := max(1, availWidth-lipgloss.Width(titleLeft)-lipgloss.Width(scrollInfo))
	headerLine := titleLeft + strings.Repeat(" ", headerGap) + scrollInfo

	// Multi-file tab bar
	tabBar := renderDiffTabBar(m.modals.diff.files, idx, availWidth)

	// File info line with path, additions (+) and deletions (-)
	pathStyled := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(th.TextPrimary)).Render(file.Path)
	statsStyled := fmt.Sprintf(" %s %s",
		lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Bold(true).Render(fmt.Sprintf("+%d", file.Additions)),
		lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Bold(true).Render(fmt.Sprintf("-%d", file.Deletions)),
	)
	if file.NoStats {
		statsStyled = ""
	}
	if file.IsBinary {
		statsStyled += " " + lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render("[binary]")
	}

	var lines []string
	lines = append(lines, headerLine)
	if tabBar != "" {
		lines = append(lines, tabBar)
	}
	lines = append(lines, pathStyled+statsStyled)
	lines = append(lines, "")

	if totalLines == 0 {
		lines = append(lines, "  "+styleTextMuted().Italic(true).Render("(no changes)"))
	} else {
		endIdx := min(totalLines, scrollY+visibleLines)
		numWidth := len(strconv.Itoa(totalLines))
		if numWidth < 2 {
			numWidth = 2
		}
		for i := scrollY; i < endIdx; i++ {
			lineNumStr := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).
				Render(fmt.Sprintf("%*d │ ", numWidth, i+1))
			rawLine := file.Lines[i]
			maxContentWidth := max(10, availWidth-numWidth-4)
			lineContent := sanitizeAndTruncateLine(rawLine, maxContentWidth)

			var contentStyled string
			if strings.HasPrefix(rawLine, "diff --git") || strings.HasPrefix(rawLine, "index ") {
				contentStyled = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Bold(true).Render(lineContent)
			} else if strings.HasPrefix(rawLine, "---") {
				contentStyled = lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Bold(true).Render(lineContent)
			} else if strings.HasPrefix(rawLine, "+++") {
				contentStyled = lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Bold(true).Render(lineContent)
			} else if strings.HasPrefix(rawLine, "@@") {
				contentStyled = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render(lineContent)
			} else if strings.HasPrefix(rawLine, "+") {
				contentStyled = lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Render(lineContent)
			} else if strings.HasPrefix(rawLine, "-") {
				contentStyled = lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Render(lineContent)
			} else {
				contentStyled = styleTextPrimary().Render(lineContent)
			}

			lines = append(lines, lineNumStr+contentStyled)
		}
	}

	lines = append(lines, "")

	// Footer hint or copy feedback
	if m.input.copyFeedback != "" && time.Now().Before(m.input.copyFeedbackExpiresAt) {
		mark, color := "✓", th.SuccessGreen
		if m.input.copyFeedbackError {
			mark, color = "!", th.WarningAmber
		}
		lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Bold(true).Render(mark+" "+m.input.copyFeedback))
	} else {
		hint := styleTextMuted().Render("1–9 jump · Tab switch · C copy · Esc close")
		lines = append(lines, hint)
	}

	return renderCardSurface(cardStyle, strings.Join(lines, "\n"))
}

// renderShortcutsPanel renders the keyboard shortcut cheat sheet in a 3-column layout.
func renderShortcutsPanel(width int) string {
	title := styleTextPrimary().Bold(true).Render("Keyboard Shortcuts")

	col1Title := styleTextPrimary().Bold(true).Underline(true).Render("Compose")
	col1Items := []struct{ Key, Desc string }{
		{"/", "Commands"},
		{"Esc", "Edit last message"},
		{"/clear", "Clear view"},
		{"Up / Down", "Prompt history"},
		{"Shift+Enter", "New line"},
		{"Mouse Drag", "Select input text"},
		{"Shift+←/→", "Select input text"},
		{"Ctrl+G", "Select all input"},
		{"Ctrl+C", "Copy / stop / quit"},
	}

	col2Title := styleTextPrimary().Bold(true).Underline(true).Render("Session")
	col2Items := []struct{ Key, Desc string }{
		{"Enter", "Send message"},
		{"/resume", "Switch session"},
		{"Shift+Tab", "Toggle Plan mode"},
		{"/permissions", "Switch permission mode"},
		{"/model", "Switch model"},
		{"/status", "Show status"},
		{"/sessions", "List sessions"},
	}

	col3Title := styleTextPrimary().Bold(true).Underline(true).Render("Transcript")
	col3Items := []struct{ Key, Desc string }{
		{"Mouse Drag", "Select & auto-copy"},
		{"Scroll", "History scroll"},
		{"Ctrl+O", "Expand/collapse all rounds"},
		{"Ctrl+D", "Workspace diff viewer"},
		{"Ctrl+C", "Copy selection"},
		{"Esc", "Clear selection"},
	}

	formatCol := func(colTitle string, items []struct{ Key, Desc string }) string {
		lines := []string{colTitle}
		for _, it := range items {
			k := lipgloss.NewStyle().Foreground(lipgloss.Color(activeTheme().AccentBlue)).Bold(true).Render(it.Key)
			pad := max(1, 12-lipgloss.Width(k))
			d := styleTextPrimary().Render(it.Desc)
			lines = append(lines, k+strings.Repeat(" ", pad)+d)
		}
		return strings.Join(lines, "\n")
	}

	col1 := formatCol(col1Title, col1Items)
	col2 := formatCol(col2Title, col2Items)
	col3 := formatCol(col3Title, col3Items)

	var colsContent string
	if width >= 94 {
		colsContent = lipgloss.JoinHorizontal(lipgloss.Top, col1, "   ", col2, "   ", col3)
	} else {
		colsContent = col1 + "\n\n" + col2 + "\n\n" + col3
	}

	hint := styleTextMuted().Render("Esc close")
	panelContent := title + "\n\n" + colsContent + "\n\n" + hint

	cardStyle := panelCardStyle(width)

	return renderCardSurface(cardStyle, panelContent)
}

func renderTitleModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.title
	sessionID := m.sessionID
	if sessionID == "" {
		sessionID = "(pending)"
	}
	inputLine := lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("› ") +
		styleTextPrimary().Render(sanitizeAndTruncateLine(terminaltext.Sanitize(p.value), max(6, inner-4))) + "▏"
	lines := []string{
		styleTextPrimary().Bold(true).Render("Session title"),
		"",
		inputLine,
		styleTextMuted().Render(sanitizeAndTruncateLine("Session: "+sessionID, inner)),
		"",
		styleTextMuted().Render(ansi.Wrap("Type title · Enter save · Ctrl+U clear · Esc cancel", inner, " ")),
	}
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

func renderExportModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.export
	labels := make([]string, len(exportFormatOptions))
	for i, opt := range exportFormatOptions {
		labels[i] = opt.lbl
	}
	track := renderLabeledTrack(labels, p.formatIndex, th.AccentBlue, inner)
	pathText := sanitizeAndTruncateLine(terminaltext.Sanitize(p.previewPath()), max(8, inner-8))
	pathLine := styleTextMuted().Render("Path: " + pathText)
	hint := "←→ / 1–3 format · Tab edit path · Enter export · Esc cancel"
	if p.editingPath {
		pathLine = styleTextPrimary().Render("Path: " + sanitizeAndTruncateLine(terminaltext.Sanitize(p.customPath), max(8, inner-9)) + "▏")
		hint = "Type path · Tab format · Ctrl+U clear · Enter export · Esc back"
	}
	lines := []string{
		styleTextPrimary().Bold(true).Render("Export transcript"),
		"",
		track,
		pathLine,
		"",
		styleTextMuted().Render(ansi.Wrap(hint, inner, " ")),
	}
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

func renderGoalModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.goal
	goal := m.run.goal

	if goal == nil {
		lines := []string{styleTextPrimary().Bold(true).Render("Goal")}
		if m.planMode {
			lines = append(lines, "", styleTextMuted().Render(ansi.Wrap("Exit Plan mode before starting a goal.", inner, " ")), "", styleTextMuted().Render("Esc close"))
			return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
		}
		objPrefix := "  Objective: "
		if p.focus == 0 {
			objPrefix = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("› ") + styleTextPrimary().Bold(true).Render("Objective: ")
		} else {
			objPrefix = styleTextMuted().Render(objPrefix)
		}
		objVal := sanitizeAndTruncateLine(terminaltext.Sanitize(p.objective), max(6, inner-15))
		if p.focus == 0 {
			objVal += "▏"
		} else if objVal == "" {
			objVal = "(required)"
		}
		budgetPrefix := "  Budget:    "
		if p.focus == 1 {
			budgetPrefix = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("› ") + styleTextPrimary().Bold(true).Render("Budget:    ")
		} else {
			budgetPrefix = styleTextMuted().Render(budgetPrefix)
		}
		spec := goalBudgetSliderSpec(p.budgetTokens)
		track, valLabel := renderContinuousSlider(spec, p.budgetTokens, p.focus == 1, p.focus == 1 && p.editingBudgetRaw, p.budgetInput, th.AccentBlue, clamp(inner-30, 8, 28))
		lines = append(lines, "", objPrefix+styleTextPrimary().Render(objVal), budgetPrefix+track+"  "+valLabel)
		if p.notice != "" {
			lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render(sanitizeAndTruncateLine(p.notice, inner)))
		}
		hint := "Type objective · Tab budget · Enter start · Esc cancel"
		if p.focus == 1 {
			if p.editingBudgetRaw {
				hint = "Exact budget (e.g. 250K / 1.5M / off) · Enter set · Ctrl+U clear · Esc cancel"
			} else {
				hint = "←→ slide · Shift+←→ fast · e/click value exact · 0 Off · Tab objective · Enter start"
			}
		}
		lines = append(lines, "", styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
		return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
	}

	statusColor := th.AccentBlue
	switch goal.Status {
	case goals.StatusActive:
		statusColor = th.SuccessGreen
	case goals.StatusPaused:
		statusColor = th.WarningAmber
	}
	header := styleTextPrimary().Bold(true).Render("Goal") + "  " +
		lipgloss.NewStyle().Foreground(lipgloss.Color(statusColor)).Bold(true).Render("● "+string(goal.Status))
	lines := []string{header, ""}

	if p.confirmClear {
		lines = append(lines,
			lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render("Clear this goal?"),
			styleTextMuted().Render(ansi.Wrap(terminaltext.Sanitize(goal.Objective), inner, " ")),
			"",
			styleTextMuted().Render("y / Enter clear · n / Esc cancel"),
		)
		return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
	}

	if p.editingBudget {
		spec := goalBudgetSliderSpec(p.budgetTokens)
		track, valLabel := renderContinuousSlider(spec, p.budgetTokens, true, p.editingBudgetRaw, p.budgetInput, th.AccentBlue, clamp(inner-20, 10, 36))
		lines = append(lines,
			styleTextPrimary().Bold(true).Render("Token budget"),
			"",
			track+"  "+valLabel,
		)
		if p.notice != "" {
			lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render(sanitizeAndTruncateLine(p.notice, inner)))
		}
		hint := "←→ slide · Shift+←→ fast · e/click value exact · 0 Off · Enter apply · Esc back"
		if p.editingBudgetRaw {
			hint = "Exact budget (e.g. 250K / 1.5M / off) · Enter set · Ctrl+U clear · Esc cancel"
		}
		lines = append(lines, "", styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
		return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
	}

	if p.editingObjective {
		lines = append(lines,
			styleTextPrimary().Bold(true).Render("Edit objective"),
			"",
			lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("› ")+
				styleTextPrimary().Render(sanitizeAndTruncateLine(terminaltext.Sanitize(p.objective), max(6, inner-4)))+"▏",
		)
		if p.notice != "" {
			lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render(sanitizeAndTruncateLine(p.notice, inner)))
		}
		lines = append(lines, "", styleTextMuted().Render(ansi.Wrap("Enter save · Ctrl+U clear · Esc back", inner, " ")))
		return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
	}

	lines = append(lines, styleTextPrimary().Render(ansi.Wrap(terminaltext.Sanitize(goal.Objective), inner, " ")))
	if goal.TokenBudget != nil && *goal.TokenBudget > 0 {
		ratio := float64(goal.TokensUsed) / float64(*goal.TokenBudget)
		bar := renderProgressBar(ratio, min(20, max(8, inner-24)))
		lines = append(lines, styleTextMuted().Render(fmt.Sprintf("Budget: %s %s / %s", bar, formatCompactTokens(goal.TokensUsed), formatCompactTokens(*goal.TokenBudget))))
	} else {
		lines = append(lines, styleTextMuted().Render(fmt.Sprintf("Tokens used: %s · Budget: Off", formatCompactTokens(goal.TokensUsed))))
	}
	if p.notice != "" {
		lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render(sanitizeAndTruncateLine(p.notice, inner)))
	}
	toggleLabel := "p/Enter resume"
	if goal.Status == goals.StatusActive {
		toggleLabel = "p/Enter pause"
	}
	hint := toggleLabel + " · e edit · b budget · c clear · Esc close"
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

func renderToolchainsModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.toolchains

	var body []string
	body = append(body, styleTextPrimary().Bold(true).Render(fmt.Sprintf("Configured (%d)", len(p.configured))))
	if len(p.configured) == 0 {
		body = append(body, styleTextMuted().Render("  None configured"))
	} else {
		for _, path := range p.configured {
			body = append(body, "  "+styleTextPrimary().Render(sanitizeAndTruncateLine(path, max(8, inner-2))))
		}
	}
	body = append(body, "")
	body = append(body, styleTextPrimary().Bold(true).Render(fmt.Sprintf("Detected (%d)", len(p.detected))))
	if len(p.detected) == 0 {
		body = append(body, styleTextMuted().Render("  No host toolchains detected on PATH"))
	} else {
		for _, c := range p.detected {
			root := c.RootInfo()
			status := "new"
			color := th.WarningAmber
			if slices.Contains(p.configured, root) {
				status = "configured"
				color = th.SuccessGreen
			}
			badge := lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render("[" + status + "]")
			line := fmt.Sprintf("  %s %s · %s", c.Name, badge, root)
			body = append(body, ansi.Truncate(line, inner, "…"))
		}
	}

	visible := 10
	if m.height > 0 {
		visible = clamp(m.height-14, 4, 14)
	}
	maxScroll := max(0, len(body)-visible)
	p.scroll = clamp(p.scroll, 0, maxScroll)
	end := min(len(body), p.scroll+visible)

	lines := []string{styleTextPrimary().Bold(true).Render("Toolchains"), ""}
	lines = append(lines, body[p.scroll:end]...)
	if p.notice != "" {
		lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render(sanitizeAndTruncateLine(p.notice, inner)))
	}
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap("r / Enter refresh & save · d re-detect · ↑↓ scroll · Esc close", inner, " ")))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

func renderInspectorModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.inspector
	accent := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(th.AccentBlue))
	tab := func(label string, active bool) string {
		if active {
			return accent.Underline(true).Render(label)
		}
		return styleTextMuted().Render(label)
	}
	headerLeft := tab("Status", p.tab == 0) + "   " + tab("Context", p.tab == 1)

	rawText := m.inspectorTabText(p.tab)
	rawLines := strings.Split(rawText, "\n")
	visible := m.inspectorVisibleLines()
	maxScroll := max(0, len(rawLines)-visible)
	scrollY := clamp(p.scroll, 0, maxScroll)
	p.scroll = scrollY
	end := min(len(rawLines), scrollY+visible)

	scrollInfo := styleTextMuted().Render(fmt.Sprintf("%d–%d/%d", scrollY+1, end, len(rawLines)))
	gap := max(1, inner-lipgloss.Width(headerLeft)-lipgloss.Width(scrollInfo))
	lines := []string{headerLeft + strings.Repeat(" ", gap) + scrollInfo, ""}
	for i := scrollY; i < end; i++ {
		text := strings.ReplaceAll(strings.ReplaceAll(rawLines[i], "**", ""), "`", "")
		text = sanitizeAndTruncateLine(text, inner)
		if strings.HasPrefix(strings.TrimSpace(rawLines[i]), "**") {
			lines = append(lines, styleTextPrimary().Bold(true).Render(text))
		} else {
			lines = append(lines, styleTextPrimary().Render(text))
		}
	}
	lines = append(lines, "")
	if m.input.copyFeedback != "" && time.Now().Before(m.input.copyFeedbackExpiresAt) {
		lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Bold(true).Render("✓ "+m.input.copyFeedback))
	} else {
		lines = append(lines, styleTextMuted().Render(ansi.Wrap("←→ / Tab switch · ↑↓ scroll · c copy · Esc close", inner, " ")))
	}
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

func renderHelpModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.help
	header := styleTextPrimary().Bold(true).Render("Commands") + styleTextMuted().Render(fmt.Sprintf("  %d", len(p.items)))
	search := styleTextMuted().Render("Search  ") + styleTextPrimary().Render(sanitizeAndTruncateLine(terminaltext.Sanitize(p.query), max(6, inner-10))) + "▏"
	lines := []string{header, search, ""}
	if len(p.items) == 0 {
		lines = append(lines, styleTextMuted().Render("  No matching commands"))
	} else {
		rows := m.helpVisibleRows()
		p.scroll = clamp(p.scroll, max(0, p.selected-rows+1), min(p.selected, max(0, len(p.items)-rows)))
		end := min(len(p.items), p.scroll+rows)
		leftCol := 16
		for _, item := range p.items {
			leftCol = max(leftCol, min(20, lipgloss.Width(item.Name)+2))
		}
		for i := p.scroll; i < end; i++ {
			item := p.items[i]
			marker := "  "
			if i == p.selected {
				marker = "› "
			}
			cmdText := item.Name + strings.Repeat(" ", max(1, leftCol-lipgloss.Width(item.Name)))
			desc := terminaltext.Sanitize(item.Summary)
			row := marker + cmdText + desc
			if lipgloss.Width(row) > inner {
				row = ansi.Truncate(row, inner, "…")
			}
			if i == p.selected {
				pad := max(0, inner-lipgloss.Width(row))
				lines = append(lines, styleSelectedRow().Render(row+strings.Repeat(" ", pad)))
			} else {
				cmdStyled := lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render(cmdText)
				descWidth := max(0, inner-lipgloss.Width(marker)-lipgloss.Width(cmdText))
				descStyled := styleTextMuted().Render(ansi.Truncate(desc, descWidth, "…"))
				lines = append(lines, marker+cmdStyled+descStyled)
			}
		}
	}
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap("Type to filter · ↑↓ select · Enter run · ? shortcuts · Esc close", inner, " ")))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

func renderMemoryModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.memory
	s := p.server
	dot := styleTextMuted().Render("○ Disabled")
	if s.Enabled && s.Connected {
		dot = lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Bold(true).Render(fmt.Sprintf("● Connected · %d tools", s.ToolCount))
	} else if s.Enabled {
		dot = lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Bold(true).Render("◐ Enabled (disconnected)")
	}
	lines := []string{
		styleTextPrimary().Bold(true).Render("Memory · Engram"),
		"",
		dot,
		styleTextMuted().Render(ansi.Wrap("Loads relevant project context at conversation start and saves durable findings after tasks succeed.", inner, " ")),
	}
	if s.LastError != "" {
		lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render(sanitizeAndTruncateLine("Error: "+s.LastError, inner)))
	}
	if p.notice != "" {
		lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Render(sanitizeAndTruncateLine(p.notice, inner)))
	}
	hint := "Enter / Space toggle · r refresh · Esc close"
	if m.taskBusy() {
		hint = "r refresh · Esc close (task running)"
	}
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

func renderQueueModal(m *tuiModel, width int) string {
	th := activeTheme()
	inner := max(20, width-4)
	p := m.modals.queue
	items := m.run.queuedTurns
	lines := []string{styleTextPrimary().Bold(true).Render(fmt.Sprintf("Cancel queued turn (%d)", len(items)))}
	visible := 8
	start := 0
	if p.selected >= visible {
		start = p.selected - visible + 1
	}
	end := min(len(items), start+visible)
	for i := start; i < end; i++ {
		item := items[i]
		rawText := ""
		for j := len(m.entries) - 1; j >= 0; j-- {
			if m.entries[j].Kind == KindQueued && m.entries[j].ToolCallID == item.ExecutionID {
				rawText = m.entries[j].Text
				break
			}
		}
		text := sanitizeAndTruncateLine(cleanToolInline(rawText), max(8, inner-8))
		if text == "" {
			text = item.ExecutionID
		}
		row := fmt.Sprintf("%d. %s", i+1, text)
		if i == p.selected {
			plain := sanitizeAndTruncateLine("› "+row, inner)
			lines = append(lines, styleSelectedRow().Render(plain+strings.Repeat(" ", max(0, inner-lipgloss.Width(plain)))))
		} else {
			lines = append(lines, "  "+styleTextPrimary().Render(row))
		}
	}
	lines = append(lines, "", styleTextMuted().Render(ansi.Wrap("↑↓ select · Enter cancel · a cancel all · Esc close", inner, " ")))
	_ = th
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}
