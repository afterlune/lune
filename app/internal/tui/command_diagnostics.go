package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
	"github.com/afterlune/lune/app/internal/goalcmd"
)

type inspectorModalState struct {
	tab    int // 0 = Status, 1 = Context
	scroll int
}

func (m *tuiModel) inspectorVisibleLines() int {
	if m.height <= 0 {
		return 12
	}
	return clamp(m.height-12, 5, 20)
}

func (m *tuiModel) openInspectorModal(tab int) (tea.Model, tea.Cmd) {
	m.modals.open()
	m.modals.inspector = &inspectorModalState{tab: clamp(tab, 0, 1)}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) inspectorTabText(tab int) string {
	if tab == 1 {
		return m.renderContextDiagnostics()
	}
	return m.renderStatusTable()
}

func (m *tuiModel) handleInspectorModalKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.inspector
	if p == nil {
		return m, nil
	}
	lines := strings.Split(m.inspectorTabText(p.tab), "\n")
	visible := m.inspectorVisibleLines()
	maxScroll := max(0, len(lines)-visible)

	switch keyStr {
	case "esc", "q":
		m.modals.inspector = nil
		m.updateLayout()
		return m, nil
	case "left", "h", "1":
		if keyStr == "1" || p.tab != 0 {
			p.tab = 0
			p.scroll = 0
			m.updateLayout()
		}
		return m, nil
	case "right", "l", "2":
		if keyStr == "2" || p.tab != 1 {
			p.tab = 1
			p.scroll = 0
			m.updateLayout()
		}
		return m, nil
	case "tab", "shift+tab":
		p.tab = 1 - p.tab
		p.scroll = 0
		m.updateLayout()
		return m, nil
	case "up", "k":
		p.scroll = max(0, p.scroll-1)
	case "down", "j":
		p.scroll = min(maxScroll, p.scroll+1)
	case "pgup":
		p.scroll = max(0, p.scroll-visible)
	case "pgdown":
		p.scroll = min(maxScroll, p.scroll+visible)
	case "home", "g":
		p.scroll = 0
	case "end", "G":
		p.scroll = maxScroll
	case "c":
		text := m.inspectorTabText(p.tab)
		name := "status"
		if p.tab == 1 {
			name = "context diagnostics"
		}
		cmd := m.copyTextToClipboardAs(text, func(count int) string {
			return fmt.Sprintf("Copied %s (%d chars) to clipboard", name, count)
		})
		m.updateLayout()
		return m, cmd
	}
	m.updateLayout()
	return m, nil
}

// renderStatusTable renders a status table matching Screenshot 12.
func (m *tuiModel) outputBudgetLabel() string {
	cap := m.modelProfileMaxOutputTokens(m.activeProfile())
	settings := m.currentSessionBudgetSettings()
	if m.orchestrator.Enabled {
		settings.MaxOutputTokens = m.orchestrator.Lead(m.planMode).MaxOutputTokens
	}
	limit := settings.OutputLimit(cap)
	if m.run.processing && m.run.taskSnapshot.MaxOutputTokens > 0 {
		limit = m.run.taskSnapshot.MaxOutputTokens
	}
	if limit == 0 {
		return "Auto"
	}
	return formatTokenCount(limit)
}

func (m *tuiModel) renderStatusTable() string {
	modelName := m.currentModelDisplayName()
	if modelName == "" {
		modelName = "<default>"
	}
	permStr := string(m.activePermission())
	title := m.sessionTitle
	if title == "" {
		title = "<none>"
	}

	effort := m.currentReasoningEffortLabel()

	sessionLabel := m.sessionID
	if sessionLabel == "" {
		sessionLabel = "(pending — created with your first message)"
	}

	lines := []string{
		fmt.Sprintf("Model:          %s", modelName),
		"Output limit:   " + m.outputBudgetLabel(),
		fmt.Sprintf("Reasoning Effort: %s", effort),
		fmt.Sprintf("Directory:      %s", m.workspace),
		fmt.Sprintf("Permissions:    %s", permStr),
		fmt.Sprintf("Plan mode:      %t", m.planMode),
		fmt.Sprintf("Thread name:    %s", title),
		fmt.Sprintf("Session:        %s", sessionLabel),
		fmt.Sprintf("Theme:          %s", CurrentThemeMode()),
		fmt.Sprintf("Task:           %s", m.taskStatusLabel()),
		fmt.Sprintf("Queued:         %d waiting", len(m.run.queuedTurns)),
	}

	if exec := m.run.taskSnapshot.Execution; exec.Recovery != "" && (m.run.processing || m.hasPausedTask()) {
		lines = append(lines, fmt.Sprintf("Recovery:       %s (%s)", exec.Recovery, exec.RecoverySource))
	}
	if lead := m.agentMetrics["lead"]; lead != nil {
		s := lead.Speed
		ttft := "—"
		if s.TTFTSamples > 0 {
			ttft = fmt.Sprintf("%.2fs", s.AverageTTFTMs/1000)
		}
		lines = append(lines,
			"Generation Speed: "+speedLabel(s.GenerationTPS, s.Estimated),
			fmt.Sprintf("Generation samples: %d valid · %d skipped", s.Valid, s.Skipped),
			"Request Throughput: "+speedLabel(s.ThroughputTPS, false),
			"Average TTFT: "+ttft,
			fmt.Sprintf("Model Requests: %d · Output Tokens: %s · Reasoning Tokens: %s", s.Requests, formatTokens(s.OutputTokens), formatTokens(s.ReasoningTokens)))
	}
	if m.run.goal != nil {
		lines = append(lines, goalcmd.Summary(m.run.goal))
	}
	if m.usage.contextWindow > 0 {
		var inputLabel string
		var usedCtx int64
		if m.usage.lastInputTokens > 0 {
			usedCtx = m.usage.lastInputTokens
			inputLabel = "active prompt"
		} else {
			usedCtx = m.usage.estimatedInputTokens
			inputLabel = "est. input"
		}
		pct := 0.0
		if usedCtx > 0 {
			pct = float64(usedCtx) / float64(m.usage.contextWindow) * 100.0
		}
		lines = append(lines, fmt.Sprintf("Context Window: %s tokens (%s: %s, %.1f%% full)",
			formatTokens(m.usage.contextWindow), inputLabel, formatTokens(usedCtx), pct))
	}
	if label := m.compactionSettingsLabel(); label != "" {
		lines = append(lines, "Auto-compaction: "+label)
	}
	if m.usage.compacting {
		lines = append(lines, "Compaction:      in progress…")
	}
	if m.usage.lastInputTokens > 0 {
		lines = append(lines, "Last Prompt Cache: "+m.usage.lastCacheLabel())
	}
	if m.usage.totalTokens > 0 {
		lines = append(lines, fmt.Sprintf("Total Tokens:   in: %s (cached: %s) · out: %s (reasoning: %s) · total: %s",
			formatTokens(m.usage.totalInputTokens), m.usage.cachedLabel(),
			formatTokens(m.usage.totalOutputTokens), formatTokens(m.usage.reasoningTokens), formatTokens(m.usage.totalTokens)))
	}

	if m.commands != nil && m.sessionID != "" {
		if cmds, err := m.commands.ListCommands(context.Background(), m.sessionID); err == nil && len(cmds) > 0 {
			active := 0
			for _, c := range cmds {
				if c.Status.Active() {
					active++
				}
			}
			lines = append(lines, fmt.Sprintf("Commands:       %d active (%d total)", active, len(cmds)))
		}
	}

	totalSubs := m.totalSubagentsCount()
	activeSubs := m.activeSubagentsCount()
	lines = append(lines, fmt.Sprintf("Subagents:      %d active (%d in session); %s", activeSubs, totalSubs, m.delegationLimitsLabel()))

	return strings.Join(lines, "\n")
}

func formatTokens(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	in := fmt.Sprintf("%d", n)
	var out []byte
	rem := len(in) % 3
	if rem > 0 {
		out = append(out, in[:rem]...)
		if len(in) > rem {
			out = append(out, ',')
		}
	}
	for i := rem; i < len(in); i += 3 {
		out = append(out, in[i:i+3]...)
		if i+3 < len(in) {
			out = append(out, ',')
		}
	}
	return string(out)
}

func (m *tuiModel) renderContextDiagnostics() string {
	var lines []string
	lines = append(lines, "**Context Status & Diagnostics**\n")

	// 1. Workspace & Rules
	ws := m.workspace
	if ws == "" && m.client != nil {
		ws = m.client.Workspace()
	}
	permStr := string(m.activePermission())
	lines = append(lines, "**Workspace & Permissions:**")
	lines = append(lines, fmt.Sprintf("- Directory: `%s`", ws))
	lines = append(lines, fmt.Sprintf("- Permissions: `%s`", permStr))

	ruleFiles := []string{"AGENTS.md", "CLAUDE.md"}
	var foundRules []string
	if ws != "" {
		for _, rf := range ruleFiles {
			p := filepath.Join(ws, rf)
			if fi, err := os.Stat(p); err == nil {
				foundRules = append(foundRules, fmt.Sprintf("`%s`: Active (%s bytes)", rf, formatTokens(fi.Size())))
			}
		}
	}
	if len(foundRules) > 0 {
		lines = append(lines, fmt.Sprintf("- Rules: %s", strings.Join(foundRules, ", ")))
	} else {
		lines = append(lines, "- Rules: None detected in workspace root")
	}

	// 2. Session & Model
	modelName := m.currentModelDisplayName()
	if modelName == "" {
		modelName = "<default>"
	}
	title := m.sessionTitle
	if title == "" {
		title = "<none>"
	}
	lines = append(lines, "\n**Session & Model:**")
	lines = append(lines, fmt.Sprintf("- Active Model: `%s`", modelName), "- Output limit: "+m.outputBudgetLabel())
	sessionIDLabel := m.sessionID
	if sessionIDLabel == "" {
		sessionIDLabel = "(pending — created with your first message)"
	}
	lines = append(lines, fmt.Sprintf("- Session ID: `%s`", sessionIDLabel))
	lines = append(lines, fmt.Sprintf("- Thread: `%s`", title))

	// 3. Capabilities & Tools
	lines = append(lines, "\n**Capabilities & Tools:**")
	mcpServerCount := 0
	mcpToolCount := 0
	if m.mcp != nil {
		for _, s := range m.mcp.MCPServers() {
			if s.Enabled {
				mcpServerCount++
				mcpToolCount += s.ToolCount
			}
		}
	}
	if mcpServerCount > 0 {
		lines = append(lines, fmt.Sprintf("- MCP Servers: %d active (%d tools registered)", mcpServerCount, mcpToolCount))
	} else {
		lines = append(lines, "- MCP Servers: None active")
	}
	if m.planMode {
		lines = append(lines, "- Plan Mode: Active (selected permissions apply)")
	} else {
		lines = append(lines, "- Plan Mode: Inactive (all permitted tools available)")
	}
	if m.sandboxDisabled || os.Getenv("LUNE_SANDBOX") == "off" || os.Getenv("LUNE_NO_SANDBOX") == "1" {
		lines = append(lines, "- Sandbox: Disabled (--no-sandbox / LUNE_SANDBOX=off); Plan commands will fail closed")
	} else {
		diag := sandbox.Diagnostics()
		if diag.BwrapUnavailableReason != "" {
			lines = append(lines, fmt.Sprintf("- Sandbox: %s (Bubblewrap unavailable: %s; in-workspace protected subpaths rely on file-tool enforcement)",
				diag.Backend, diag.BwrapUnavailableReason))
		} else {
			lines = append(lines, fmt.Sprintf("- Sandbox: %s", diag.Backend))
		}
	}

	// 4. Context Window & Token Utilization
	lines = append(lines, "\n**Context Window Utilization:**")
	if m.usage.contextWindow > 0 {
		ratio := 0.0
		if m.usage.estimatedInputTokens > 0 {
			ratio = float64(m.usage.estimatedInputTokens) / float64(m.usage.contextWindow)
		}
		pct := ratio * 100.0
		progressBar := renderProgressBar(ratio, 20)
		lines = append(lines, fmt.Sprintf("- Budget: %s %.1f%% (%s / %s tokens)",
			progressBar, pct, formatTokens(m.usage.estimatedInputTokens), formatTokens(m.usage.contextWindow)))
	} else {
		lines = append(lines, "- Budget: Standard context window (no provider limit reported yet)")
	}
	if label := m.compactionSettingsLabel(); label != "" {
		lines = append(lines, "- Auto-compaction: "+label)
	}
	lines = append(lines, fmt.Sprintf("- Session Cumulative Tokens: in: %s (cached: %s) · out: %s (reasoning: %s) · total: %s",
		formatTokens(m.usage.totalInputTokens), m.usage.cachedLabel(),
		formatTokens(m.usage.totalOutputTokens), formatTokens(m.usage.reasoningTokens), formatTokens(m.usage.totalTokens)))
	if m.usage.lastInputTokens > 0 {
		lines = append(lines, "- Last prompt cache: "+m.usage.lastCacheLabel())
		if m.usage.lastRequestID != "" {
			lines = append(lines, fmt.Sprintf("- Last main request: %s (attempt %d, input %s)", m.usage.lastRequestID, m.usage.lastRequestAttempt, formatTokens(m.usage.lastInputTokens)))
			changes := strings.Join(m.usage.lastRequestChanges, ", ")
			if changes == "" {
				changes = "no local prefix changes"
			}
			lines = append(lines, "- Local request changes: "+changes+" (not provider cache eviction reasons)")
		}
	}

	// 5. Conversation Metrics
	userTurns := 0
	asstTurns := 0
	toolTurns := 0
	for _, e := range m.entries {
		switch e.Kind {
		case KindUser:
			userTurns++
		case KindAssistant:
			asstTurns++
		case KindTool:
			toolTurns++
		}
	}
	lines = append(lines, fmt.Sprintf("- Conversation turns: %d total (%d user, %d assistant, %d tool calls)",
		len(m.entries), userTurns, asstTurns, toolTurns))
	totalSubs := m.totalSubagentsCount()
	activeSubs := m.activeSubagentsCount()
	lines = append(lines, fmt.Sprintf("- Subagents: %d active (%d total in session); %s; use `/agents` to inspect", activeSubs, totalSubs, m.delegationLimitsLabel()))

	// 6. Session Commands
	lines = append(lines, "\n**Session Commands:**")
	if m.commands != nil && m.sessionID != "" {
		if cmds, err := m.commands.ListCommands(context.Background(), m.sessionID); err == nil {
			active := 0
			for _, c := range cmds {
				if c.Status.Active() {
					active++
				}
			}
			if len(cmds) > 0 {
				lines = append(lines, fmt.Sprintf("- Processes: %d active (%d total, use `/ps` to inspect)", active, len(cmds)))
			} else {
				lines = append(lines, "- Processes: None in current session")
			}
		} else {
			lines = append(lines, fmt.Sprintf("- Process Manager: unavailable (%v)", err))
		}
	} else {
		lines = append(lines, "- Processes: None in current session")
	}

	return strings.Join(lines, "\n")
}

func formatPromptCacheBreakdown(inputTokens, cachedTokens int64) string {
	if cachedTokens < 0 {
		cachedTokens = 0
	}
	if cachedTokens > inputTokens {
		cachedTokens = inputTokens
	}
	missed := inputTokens - cachedTokens
	rate := 0.0
	if inputTokens > 0 {
		rate = float64(cachedTokens) * 100 / float64(inputTokens)
	}
	return fmt.Sprintf("%s cached, %s uncached (%.1f%% hit)", formatTokens(cachedTokens), formatTokens(missed), rate)
}

func renderProgressBar(ratio float64, width int) string {
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	filled := int(ratio * float64(width))
	if filled > width {
		filled = width
	}
	empty := width - filled
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", empty) + "]"
}
