package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/afterlune/lune/app/extensions/subagent"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/afterlune/lune/app/internal/slashcmd"
	"github.com/afterlune/lune/app/internal/toolchains"
)

// Keep the terminal selection separate from the registry shared by all sessions.
type cliPermissions struct {
	cliCore
	id                string
	mode              core.PermissionMode
	pending           bool
	plan, pendingPlan bool
	planMode          core.PermissionMode
}

func (p *cliPermissions) bind(saved core.Session) {
	p.id, p.pending, p.pendingPlan = saved.ID, false, false
	p.mode, p.planMode = settings.PermissionPresets(saved.Settings)
}
func (p *cliPermissions) PermissionMode() core.PermissionMode {
	if p.plan {
		return p.planMode
	}
	return p.mode
}
func (p *cliPermissions) SetPermissionMode(mode core.PermissionMode) error {
	if p.plan {
		if p.id != "" {
			ctx := context.Background()
			_, err := p.ModifySessionSettings(ctx, p.id, func(s *core.SessionSettings) error {
				var err error
				s.Extensions, err = workflowplan.SetPreferredPermissionMode(s.Extensions, mode)
				return err
			})
			if err != nil {
				return err
			}
		}
		p.planMode, p.pendingPlan = mode, p.id == ""
		return nil
	}
	if p.id != "" {
		if err := p.SetSessionPermissionMode(context.Background(), p.id, mode); err != nil {
			return err
		}
	}
	p.mode, p.pending = mode, p.id == ""
	return nil
}

func handleCoreCLIPermissions(client cliCore, line string, stdout, stderr io.Writer) {
	fields := strings.Fields(line)
	if len(fields) == 1 {
		if p, ok := client.(*cliPermissions); ok {
			fmt.Fprintf(stdout, "Normal: %s · Plan: %s\n", p.mode, p.planMode)
		}
		mode := client.PermissionMode()
		fmt.Fprintf(stdout, "Permission mode: %s\nAvailable modes: %s\n", mode, slashcmd.PermissionModeUsage())
		return
	}
	if len(fields) != 2 {
		fmt.Fprintf(stderr, "usage: /permissions [%s]\n", strings.Join(slashcmd.PermissionModeNames(), "|"))
		return
	}
	mode, err := slashcmd.ParsePermissionMode(fields[1])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return
	}
	if err := client.SetPermissionMode(mode); err != nil {
		fmt.Fprintln(stderr, err)
		return
	}
	fmt.Fprintf(stdout, "Permissions · %s\n", mode)
}

func handleCoreCLIToolchains(workspace string, opts LaunchOptions, line string, stdout, stderr io.Writer) {
	fields := strings.Fields(line)
	subcmd := ""
	if len(fields) > 1 {
		subcmd = strings.ToLower(fields[1])
	}
	switch subcmd {
	case "", "list":
		if opts.Toolchains == nil {
			fmt.Fprintln(stderr, "Command toolchain configuration is unavailable.")
			return
		}
		current := opts.Toolchains.CommandToolchainPaths()
		if len(current) == 0 {
			fmt.Fprintln(stdout, "No command toolchains configured. Use '/toolchains detect' or '/toolchains refresh'.")
			return
		}
		fmt.Fprintf(stdout, "Configured toolchains (%d):\n", len(current))
		for _, p := range current {
			fmt.Fprintf(stdout, "  - %s\n", p)
		}
	case "detect":
		candidates := toolchains.Detect()
		if len(candidates) == 0 {
			fmt.Fprintln(stdout, "No host toolchains detected on PATH.")
			return
		}
		fmt.Fprintf(stdout, "Detected host toolchains (%d):\n", len(candidates))
		for _, c := range candidates {
			fmt.Fprintf(stdout, "  - %s: %s (root: %s)\n", c.Name, c.Executable, c.RootInfo())
		}
	case "refresh":
		roots, err := opts.preferences.RefreshToolchains(workspace, opts.Toolchains)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return
		}
		fmt.Fprintf(stdout, "Refreshed toolchains (%d):\n", len(roots))
		for _, p := range roots {
			fmt.Fprintf(stdout, "  - %s\n", p)
		}
	default:
		fmt.Fprintln(stderr, "usage: /toolchains [list|detect|refresh]")
	}
}

func cliModelView(client cliCore, id, title string, planning bool) (core.Session, string, string, bool) {
	ctx := context.Background()
	saved, err := client.GetSession(ctx, id)
	if title == "" {
		title = saved.Title
	}
	if title == "" {
		title = "<untitled>"
	}
	if err == nil {
		if roles, e := subagent.OrchestratorFromSession(saved.Settings); e == nil && roles.Enabled {
			lead := roles.Lead(planning)
			saved.Settings = subagent.RoleBudgetSettings(saved.Settings, lead)
			saved.Settings.ModelProfile, saved.Settings.ReasoningEffort = lead.Profile, lead.Effort
		}
		if opt, ok := settings.FindProfile(client.ListModelProfiles(), saved.Settings.ModelProfile); ok {
			return saved, opt.Model, title, true
		}
	}
	return saved, client.ModelForSession(ctx, id), title, err == nil
}

func handleCoreCLIStatus(client cliCore, sessionID, sessionTitle string, planMode bool, stdout io.Writer) {
	workspace, mode := client.Workspace(), client.PermissionMode()
	saved, model, sessionTitle, loaded := cliModelView(client, sessionID, sessionTitle, planMode)
	fmt.Fprintf(stdout, "Session ID:  %s\n", sessionID)
	fmt.Fprintf(stdout, "Title:       %s\n", sessionTitle)
	fmt.Fprintf(stdout, "Model:       %s\n", model)
	fmt.Fprintf(stdout, "Workspace:   %s\n", workspace)
	fmt.Fprintf(stdout, "Permissions: %s (Plan mode: %v)\n", mode, planMode)
	if loaded {
		if o, err := subagent.OrchestratorFromSession(saved.Settings); err == nil && o.Enabled {
			lead := o.Lead(planMode)
			fmt.Fprintf(stdout, "Orchestrator: %s (%s)\n", cleanCLIInlineText(lead.Profile), settings.StoredEffort(lead.Effort))
		}
		if last, ok := latestMainUsage(saved); ok {
			fmt.Fprintf(stdout, "Last request: %s", cleanCLIInlineText(last.Model))
			if last.ContextWindow > 0 {
				fmt.Fprintf(stdout, " · context %d", last.ContextWindow)
			}
			if last.MaxOutputTokens > 0 {
				fmt.Fprintf(stdout, " · output limit %d", last.MaxOutputTokens)
			}
			fmt.Fprintln(stdout)
		}
		usage := saved.SessionUsage
		fmt.Fprintf(stdout, "Session tokens: %d input (%s cached), %d output, %d total, %d model requests\n", usage.Input, cacheCountLabel(usage), usage.Output, usage.Total, usage.Requests)
	}
}

func handleCoreCLIModel(client cliCore, sessionID, line string, stdout, stderr io.Writer) *core.SessionSettings {
	fields := strings.Fields(line)
	ctx := context.Background()
	profiles := client.ListModelProfiles()
	if len(fields) == 1 {
		current := client.ModelForSession(ctx, sessionID)
		fmt.Fprintf(stdout, "Current model: %s\n", current)
		if len(profiles) > 0 {
			fmt.Fprintln(stdout, "Available model profiles:")
			for _, p := range profiles {
				fmt.Fprintf(stdout, "  - %-16s (%s / %s)\n", p.Profile, p.Provider, p.Model)
			}
		}
		return nil
	}
	option, valid := settings.FindModelChoice(profiles, fields[1])
	if !valid {
		var names []string
		for _, p := range profiles {
			names = append(names, p.Profile)
		}
		fmt.Fprintf(stderr, "Unknown model profile %q. Available profiles: %s\n", fields[1], strings.Join(names, ", "))
		return nil
	}
	choice, err := settings.ApplyModelProfile(ctx, client, sessionID, option.Profile)
	if err != nil {
		fmt.Fprintf(stderr, "error: set model: %v\n", err)
		return nil
	}
	fmt.Fprintf(stdout, "Model · %s\n", client.ModelForSession(ctx, sessionID))
	return &choice
}

func handleCoreCLISessions(client cliCore, currentSessionID, line string, stdout, stderr io.Writer) {
	fields := strings.Fields(line)
	query := ""
	if len(fields) > 1 {
		query = strings.ToLower(strings.Join(fields[1:], " "))
	}
	ctx := context.Background()
	limit := 20
	if query != "" {
		limit = 100
	}
	sessions, err := client.ListSessions(ctx, limit, false)
	if err != nil {
		fmt.Fprintf(stderr, "error: list sessions: %v\n", err)
		return
	}
	if len(sessions) == 0 {
		fmt.Fprintln(stdout, "No sessions")
		return
	}
	var filtered []core.Session
	for _, s := range sessions {
		if query == "" {
			filtered = append(filtered, s)
		} else {
			if strings.Contains(strings.ToLower(s.ID), query) || strings.Contains(strings.ToLower(s.Title), query) {
				filtered = append(filtered, s)
			}
		}
	}
	if len(filtered) == 0 {
		fmt.Fprintf(stdout, "No sessions matching %q.\n", query)
		return
	}
	if query != "" {
		fmt.Fprintf(stdout, "Matching sessions (%d found for %q):\n", len(filtered), query)
	} else {
		fmt.Fprintln(stdout, "Recent sessions:")
	}
	for _, s := range filtered {
		prefix := "  "
		if s.ID == currentSessionID {
			prefix = "> "
		}
		shortID := s.ID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		title := s.Title
		if title == "" {
			title = "<untitled>"
		}
		timeStr := s.UpdatedAt.Format("2006-01-02 15:04:05")
		fmt.Fprintf(stdout, "%s%-14s %-25s %s\n", prefix, shortID, title, timeStr)
	}
	fmt.Fprintln(stdout, "Use /resume <session-id|prefix> to restore a session.")
}

func handleCoreCLIContext(client cliCore, sessionID, sessionTitle string, planMode bool, stdout io.Writer) {
	workspace, mode := client.Workspace(), client.PermissionMode()
	saved, model, sessionTitle, loaded := cliModelView(client, sessionID, sessionTitle, planMode)

	fmt.Fprintln(stdout, "Context Status & Diagnostics")
	fmt.Fprintln(stdout, "")
	fmt.Fprintln(stdout, "Workspace & Permissions:")
	fmt.Fprintf(stdout, "  Directory:   %s\n", workspace)
	permStr := string(mode)
	fmt.Fprintf(stdout, "  Permissions: %s\n", permStr)

	ruleFiles := []string{"AGENTS.md", "CLAUDE.md"}
	var foundRules []string
	if workspace != "" {
		for _, rf := range ruleFiles {
			p := filepath.Join(workspace, rf)
			if fi, err := os.Stat(p); err == nil {
				foundRules = append(foundRules, fmt.Sprintf("%s (%d bytes)", rf, fi.Size()))
			}
		}
	}
	if len(foundRules) > 0 {
		fmt.Fprintf(stdout, "  Rules:       %s\n", strings.Join(foundRules, ", "))
	} else {
		fmt.Fprintln(stdout, "  Rules:       None detected in workspace root")
	}

	fmt.Fprintln(stdout, "")
	fmt.Fprintln(stdout, "Session & Model:")
	fmt.Fprintf(stdout, "  Model:       %s\n", model)
	fmt.Fprintf(stdout, "  Session ID:  %s\n", sessionID)
	fmt.Fprintf(stdout, "  Title:       %s\n", sessionTitle)

	fmt.Fprintln(stdout, "")
	fmt.Fprintln(stdout, "Capabilities & Tools:")
	mcpServers := client.MCPServers()
	activeServers := 0
	activeTools := 0
	for _, s := range mcpServers {
		if s.Enabled {
			activeServers++
			activeTools += s.ToolCount
		}
	}
	if activeServers > 0 {
		fmt.Fprintf(stdout, "  MCP Servers: %d active (%d tools registered)\n", activeServers, activeTools)
	} else {
		fmt.Fprintln(stdout, "  MCP Servers: None active")
	}
	if planMode {
		fmt.Fprintln(stdout, "  Plan Mode:   Active (planning instructions, selected permissions)")
	} else {
		fmt.Fprintln(stdout, "  Plan Mode:   Inactive (all permitted tools available)")
	}

	// Session token usage and the last model request's context budget.
	if loaded {
		s := saved
		contextWindow := configuredContextWindow(client, s, model)
		if opt, ok := settings.FindProfile(client.ListModelProfiles(), s.Settings.ModelProfile); ok {
			if cap := s.Settings.OutputLimit(opt.MaxOutputTokens); cap > 0 {
				fmt.Fprintf(stdout, "  Output limit: %d\n", cap)
			}
		}
		if contextWindow > 0 {
			fmt.Fprintf(stdout, "\nContext Window:\n  Configured:  %s tokens\n", compactCLITokens(contextWindow))
		} else {
			fmt.Fprintln(stdout, "\nContext Window:\n  Configured:  unavailable")
		}
		if s.ContextEstimate > 0 {
			fmt.Fprintf(stdout, "  Compacted:   %s tokens (estimated)\n", compactCLITokens(s.ContextEstimate))
		} else if last, ok := latestMainUsage(s); ok {
			input := last.Usage.InputTokens
			if input == 0 && last.EstimatedInputTokens > 0 {
				input = last.EstimatedInputTokens
				fmt.Fprintf(stdout, "  Last prompt: %s input tokens (estimated)\n", compactCLITokens(input))
			} else if last.Usage.CacheInput() == 0 && last.Usage.InputTokensDetails.CachedTokens == 0 {
				fmt.Fprintf(stdout, "  Last prompt: %s input tokens (cache unavailable)\n", compactCLITokens(input))
			} else {
				cached, missed, hitRate := promptCacheBreakdown(input, last.Usage.InputTokensDetails.CachedTokens)
				fmt.Fprintf(stdout, "  Last prompt: %s input tokens (%s cached, %s uncached; %.1f%% hit)\n",
					compactCLITokens(input), compactCLITokens(cached), compactCLITokens(missed), hitRate)
			}
		}
		fmt.Fprintln(stdout, "")
		fmt.Fprintln(stdout, "Token Usage:")
		fmt.Fprintf(stdout, "  Input:       %d (cached: %s)\n", s.SessionUsage.Input, cacheCountLabel(s.SessionUsage))
		fmt.Fprintf(stdout, "  Output:      %d (reasoning: %d)\n", s.SessionUsage.Output, s.SessionUsage.Reasoning)
		fmt.Fprintf(stdout, "  Total:       %d\n", s.SessionUsage.Total)
	}
}

func configuredContextWindow(client cliCore, saved core.Session, model string) int64 {
	var capacity int64
	for _, profile := range client.ListModelProfiles() {
		if profile.Profile == saved.Settings.ModelProfile || saved.Settings.ModelProfile == "" && profile.Model == model {
			capacity = profile.ContextWindow
			break
		}
	}
	if w := client.ProjectContextDefaults().WindowFor(capacity, saved.Settings.ContextWindow); w > 0 {
		return w
	}
	if last, ok := latestMainUsage(saved); ok && last.ModelProfile == saved.Settings.ModelProfile {
		return last.ContextWindow
	}
	return 0
}

func latestMainUsage(saved core.Session) (core.UsageRecord, bool) {
	for i := len(saved.UsageRequests) - 1; i >= 0; i-- {
		request := saved.UsageRequests[i]
		if (request.Usage.InputTokens > 0 || request.EstimatedInputTokens > 0) && (request.Purpose == "" || request.Purpose == core.UsagePurposeMain) {
			if request.AgentID == "" || request.AgentID == "lead" {
				return request, true
			}
		}
	}
	return core.UsageRecord{}, false
}

func cacheCountLabel(usage core.UsageTotals) string {
	if usage.Input == 0 || usage.CacheInput != usage.Input {
		return "unknown"
	}
	return fmt.Sprint(usage.Cached)
}

func promptCacheBreakdown(inputTokens, cachedTokens int64) (int64, int64, float64) {
	if cachedTokens < 0 {
		cachedTokens = 0
	}
	if inputTokens <= 0 {
		return cachedTokens, 0, 0
	}
	if cachedTokens > inputTokens {
		cachedTokens = inputTokens
	}
	return cachedTokens, inputTokens - cachedTokens, float64(cachedTokens) * 100 / float64(inputTokens)
}

var validCLIEffortLevels = []string{"auto", "none", "minimal", "low", "medium", "high", "xhigh", "max"}

func normalizeCLIEffort(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto":
		return "", true
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(raw)), true
	}
	return "", false
}

func handleCoreCLIEffort(client cliCore, sessionID, line string, planMode bool, stdout, stderr io.Writer) *core.SessionSettings {
	fields := strings.Fields(line)
	ctx := context.Background()
	if len(fields) == 1 {
		saved, err := client.GetSession(ctx, sessionID)
		if err != nil {
			fmt.Fprintf(stderr, "error: get session: %v\n", err)
			return nil
		}
		current := saved.Settings.ReasoningEffort
		if roles, err := subagent.OrchestratorFromSession(saved.Settings); err == nil && roles.Enabled {
			current = roles.Lead(planMode).Effort
		}
		if current == "" {
			current = "auto"
		}

		fmt.Fprintf(stdout, "Current reasoning effort: %s\nAvailable levels: %s\n", current, strings.Join(validCLIEffortLevels, ", "))
		return nil
	}
	target, ok := normalizeCLIEffort(fields[1])
	if !ok {
		fmt.Fprintf(stderr, "Invalid reasoning effort %q. Available levels: %s\n", fields[1], strings.Join(validCLIEffortLevels, ", "))
		return nil
	}
	settings, err := client.ModifySessionSettings(ctx, sessionID, func(s *core.SessionSettings) error {
		roles, err := subagent.OrchestratorFromSession(*s)
		if err != nil {
			return err
		}
		if roles.Enabled {
			return fmt.Errorf("change the active role effort with /orchestrator in the TUI")
		}
		s.ReasoningEffort = target
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: set reasoning effort: %v\n", err)
		return nil
	}
	if target == "" {
		target = "auto"
	}
	fmt.Fprintf(stdout, "Effort · %s\n", target)
	return &settings
}

func handleCoreCLIAgents(client cliCore, runtime cliRuntime, sessionID, line string, stdout, stderr io.Writer) {
	ctx := context.Background()
	saved, err := client.GetSession(ctx, sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "error: get session: %v\n", err)
		return
	}
	fields := strings.Fields(line)
	targetAgent := ""
	if len(fields) > 1 {
		targetAgent = strings.ToLower(fields[1])
	}

	taskStatus := "idle"
	if runtime != nil {
		if state, stateErr := runtime.State(ctx); stateErr == nil && state.Task.Status != "" {
			taskStatus = string(state.Task.Status)
		}
	}

	leadUsage := saved.SessionUsage
	if val, ok := saved.AgentUsage["lead"]; ok {
		leadUsage = val
	}

	if targetAgent != "" && targetAgent != "lead" {
		usage, ok := saved.AgentUsage[targetAgent]
		if !ok {
			fmt.Fprintf(stderr, "Agent %q not found in this session.\n", fields[1])
			return
		}
		fmt.Fprintf(stdout, "Agent [%s]:\n", targetAgent)
		fmt.Fprintf(stdout, "  Role:      worker\n")
		fmt.Fprintf(stdout, "  Requests:  %d\n", usage.Requests)
		fmt.Fprintf(stdout, "  Tokens:    %d in (%s cached), %d out (%d reasoning), %d total\n",
			usage.Input, cacheCountLabel(usage), usage.Output, usage.Reasoning, usage.Total)
		return
	}

	fmt.Fprintf(stdout, "Session Agents (current task: %s):\n", taskStatus)
	fmt.Fprintf(stdout, "  - [lead] Main Agent (role: lead, requests: %d, in: %d, out: %d, total: %d)\n",
		leadUsage.Requests, leadUsage.Input, leadUsage.Output, leadUsage.Total)

	for id, usage := range saved.AgentUsage {
		if id == "lead" {
			continue
		}
		fmt.Fprintf(stdout, "  - [%s] Subagent (requests: %d, in: %d, out: %d, total: %d)\n",
			id, usage.Requests, usage.Input, usage.Output, usage.Total)
	}
}
