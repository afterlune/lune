package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/afterlune/lune/app/internal/terminaltext"
	"github.com/charmbracelet/x/ansi"
)

// scrollPillText describes what the background task is doing so the user keeps
// the state visible while reading history above the live tail.
func scrollPillText(m *tuiModel) string {
	back := "↓ Back to bottom · esc"
	if m != nil && !m.scrolledUp && m.answer.held {
		back = "↓ Back to bottom · alt+end"
	}
	if m == nil {
		return back
	}
	switch {
	case m.unseenCompletion != "":
		return m.unseenCompletion + " · " + back
	case m.usage.compacting:
		if m.usage.compactionStartedAt.IsZero() {
			return "Compacting · " + back
		}
		return "Compacting " + formatDuration(time.Since(m.usage.compactionStartedAt).Truncate(time.Second)) + " · " + back
	case m.run.processing:
		label := m.workingLabel(max(10, m.width-ansi.StringWidth(back)-14))
		if m.run.taskStartedAt.IsZero() {
			return label + " · " + back
		}
		return label + " " + formatDuration(time.Since(m.run.taskStartedAt)) + " · " + back
	case m.pausedCheckpoint != nil:
		return "Paused · " + back
	}
	return back
}

// renderScrollPill renders the floating hint pill when scrolled away from bottom.
func renderScrollPill(m *tuiModel, width int) string {
	text := scrollPillText(m)
	styled := lipgloss.NewStyle().
		Foreground(lipgloss.Color(activeTheme().AccentBlue)).
		Background(lipgloss.Color(activeTheme().CardBg)).
		Padding(0, 2).
		Render(text)
	left := max(0, (width-lipgloss.Width(styled))/2)
	return strings.Repeat(" ", left) + styled
}

// renderComposerBand renders the input between two full-width rules without a filled card surface.
func renderComposerBand(inputView string, width int) string {
	width = max(1, width)
	th := activeTheme()
	rule := lipgloss.NewStyle().Foreground(lipgloss.Color(th.Border)).Render(strings.Repeat("─", width))
	lines := strings.Split(inputView, "\n")
	rows := make([]string, 0, len(lines)+2)
	rows = append(rows, rule)
	for _, l := range lines {
		content := " " + l
		pad := max(0, width-lipgloss.Width(content))
		rows = append(rows, content+strings.Repeat(" ", pad))
	}
	rows = append(rows, rule)
	return strings.Join(rows, "\n")
}

func formatCompactTokens(n int64) string { return terminaltext.CompactTokens(n) }

// formatContextAndTokenSummary produces the 6 live metrics string for the footer:
// 1. Used context
// 2. Total context window
// 3. Percentage
// 4. Cache hit rate (Cache: X%)
// 5. Generation speed (X.X tok/s)
// 6. Cumulative session total tokens (Total: X tok)
func formatContextAndTokenSummary(m *tuiModel, maxWidth int) string {
	totalCtx := m.usage.contextWindow
	if totalCtx <= 0 {
		totalCtx = 200000 // Standard fallback context window
	}

	var ctxStr string
	switch {
	case m.usage.compacting && m.run.compactInFlight:
		ctxStr = "Context: —/" + formatCompactTokens(totalCtx)
	case m.usage.compacting && !m.run.processing:
		ctxStr = "Compacting · " + formatCompactTokens(totalCtx) + " window"
	default:
		usedCtx := m.usage.usedContext()
		pct := 0.0
		if totalCtx > 0 {
			pct = float64(usedCtx) / float64(totalCtx) * 100.0
			if pct > 100.0 {
				pct = 100.0
			}
		}
		ctxStr = fmt.Sprintf("Context: %s/%s (%.1f%%)", formatCompactTokens(usedCtx), formatCompactTokens(totalCtx), pct)
	}

	cacheStr := "Cache: " + cacheRate(m.usage.totalInputTokens, m.usage.cacheInput, m.usage.cachedTokens) + " session"

	speedStr := agentSpeedLabel(m.agentMetrics["lead"])

	totalToks := m.usage.totalTokens
	totalStr := fmt.Sprintf("Total: %s tok", formatCompactTokens(totalToks))

	full := fmt.Sprintf("%s · %s · %s · %s", ctxStr, cacheStr, speedStr, totalStr)
	if maxWidth <= 0 || lipgloss.Width(full) <= maxWidth {
		return full
	}

	// Graceful degradation when footer width is limited
	withoutTotal := fmt.Sprintf("%s · %s · %s", ctxStr, cacheStr, speedStr)
	if lipgloss.Width(withoutTotal) <= maxWidth {
		return withoutTotal
	}

	compactCtx := strings.TrimPrefix(ctxStr, "Context: ")
	compactCache := strings.TrimSuffix(cacheStr, " session")
	for _, summary := range []string{
		compactCtx + " · " + compactCache + " · " + speedStr,
		ctxStr + " · " + speedStr,
		compactCtx + " · " + speedStr,
		speedStr,
	} {
		if lipgloss.Width(summary) <= maxWidth {
			return summary
		}
	}
	return ansi.Truncate(speedStr, maxWidth, "…")
}

// renderFooter renders the bottom two-line status bar.
func renderFooter(m *tuiModel, width int) string {
	if m.run.streamOffline {
		return ansi.Truncate("Ctrl+R reconnect · Ctrl+S sessions", width, "…") + "\n" + ansi.Truncate("Session updates paused · draft retained", width, "…")
	}
	// Right side: Permission / Plan mode
	var rightStr string
	if m.planMode {
		planLabel := stylePlanPurple().Bold(true).Render("Plan · " + string(m.activePermission()))
		exitHint := styleTextMuted().Render("· Shift+Tab exit")
		rightStr = planLabel + " " + exitHint
	} else {
		permLabel := styleTextPrimary().Bold(true).Render(string(m.permissionMode))
		planHint := styleTextMuted().Render(" · Shift+Tab plan")
		rightStr = permLabel + planHint
		if m.sandboxDisabled {
			rightStr += styleTextMuted().Render(" · sandbox: off")
		}
	}
	rightLen := lipgloss.Width(rightStr)

	// Keep the model and active subagent count visible; workspace and title are secondary.
	modelName := m.currentModelDisplayName()
	modelLabel := ""
	if modelName != "" {
		modelLabel = fmt.Sprintf("%s . %s", modelName, m.currentReasoningEffortLabel())
		if m.orchestrator.Enabled {
			role := "Execution"
			if m.planMode {
				role = "Planning"
			}
			modelLabel = "Orchestrator · " + role + " · " + modelLabel
		}
		if m.fastMode && m.supportsFastMode() {
			modelLabel += " · Fast"
		}
	}
	maxSubs := m.maxParallelAgents()
	activeSubs := m.activeSubagentsCount()
	var subagentLabel string
	if m.delegationEnabled() {
		subagentLabel = fmt.Sprintf("agents %d active · %d parallel", activeSubs, maxSubs)
	} else {
		subagentLabel = fmt.Sprintf("agents %d active · disabled", activeSubs)
	}
	maxLeftWidth := max(1, width-rightLen-2)
	primaryItems := []string{subagentLabel}
	if modelLabel != "" {
		primaryItems = []string{modelLabel, subagentLabel}
	}
	rawLeft := strings.Join(primaryItems, " · ")
	if lipgloss.Width(rawLeft) > maxLeftWidth {
		compactSubagentLabel := fmt.Sprintf("agents %d/%d", activeSubs, maxSubs)
		if !m.delegationEnabled() {
			compactSubagentLabel = fmt.Sprintf("agents %d · off", activeSubs)
		}
		modelWidth := maxLeftWidth - lipgloss.Width(compactSubagentLabel) - lipgloss.Width(" · ")
		if modelLabel != "" && modelWidth > 0 {
			modelLabel = ansi.Truncate(modelLabel, modelWidth, "…")
			rawLeft = modelLabel + " · " + compactSubagentLabel
		} else {
			rawLeft = compactSubagentLabel
			if lipgloss.Width(rawLeft) > maxLeftWidth {
				rawLeft = fmt.Sprintf("agents %d", activeSubs)
			}
			if lipgloss.Width(rawLeft) > maxLeftWidth {
				rawLeft = ansi.Truncate(fmt.Sprintf("%d", activeSubs), maxLeftWidth, "…")
			}
		}
	}
	remainingWidth := maxLeftWidth - lipgloss.Width(rawLeft)
	optionalItems := []string{m.workspace}
	title := m.sessionTitle
	if title == "" {
		title = deriveSessionTitleFromEntries(m.entries)
	}
	optionalItems = append(optionalItems, title)
	for _, item := range optionalItems {
		if item == "" || remainingWidth <= lipgloss.Width(" · ") {
			continue
		}
		itemWidth := min(lipgloss.Width(item), remainingWidth-lipgloss.Width(" · "))
		if itemWidth <= 0 {
			continue
		}
		shown := ansi.Truncate(item, itemWidth, "…")
		rawLeft += " · " + shown
		remainingWidth -= lipgloss.Width(" · ") + lipgloss.Width(shown)
	}
	leftStr := styleTextMuted().Render(rawLeft)
	if modelLabel != "" && strings.HasPrefix(rawLeft, modelLabel) {
		leftStr = styleTextPrimary().Bold(true).Render(modelLabel) +
			styleTextMuted().Render(strings.TrimPrefix(rawLeft, modelLabel))
	}

	leftLen := lipgloss.Width(leftStr)
	gap := max(1, width-leftLen-rightLen)
	line1 := leftStr + strings.Repeat(" ", gap) + rightStr

	// Line 2: 6 token & context diagnostic metrics (left) + contextual hint / shortcuts (right)
	var line2RightText string
	if m.run.processing {
		var parts []string
		if m.totalSubagentsCount() > 0 {
			parts = append(parts, "/agents")
		}
		if n := len(m.run.queuedTurns); n > 0 {
			parts = append(parts, fmt.Sprintf("%d queued", n))
		}
		line2RightText = strings.Join(parts, " · ")
	} else if n := len(m.run.queuedTurns); n > 0 {
		line2RightText = fmt.Sprintf("%d queued · /cancel-queue", n)
	} else if m.input.composer.Value() == "" && len(m.input.history) > 0 {
		line2RightText = "Esc edit last"
	} else if m.totalSubagentsCount() > 0 || m.delegationEnabled() {
		line2RightText = "? shortcuts · /agents"
	} else {
		line2RightText = "? shortcuts"
	}

	if goalHint := m.goalFooter(); goalHint != "" {
		line2RightText = goalHint
	}
	line2Right := styleTextMuted().Render(line2RightText)
	right2Len := lipgloss.Width(line2Right)

	maxMetricsWidth := max(10, width-right2Len-2)
	metricsStr := formatContextAndTokenSummary(m, maxMetricsWidth)
	line2Left := styleTextMuted().Render(metricsStr)

	gap2 := max(1, width-lipgloss.Width(line2Left)-right2Len)
	line2 := line2Left + strings.Repeat(" ", gap2) + line2Right

	return line1 + "\n" + line2
}

func fitTerminalText(value string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(terminaltext.Sanitize(value), width, "…")
}
