package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/internal/filemention"
	"github.com/afterlune/lune/internal/rewind"
	"github.com/afterlune/lune/internal/settings"
)

// AutocompleteMode distinguishes between slash command suggestions and @ file mentions.
type AutocompleteMode int

const (
	AutocompleteModeCommand AutocompleteMode = iota
	AutocompleteModeFile
)

type tuiModel struct {
	spinner          spinnerState
	modelConnections ModelConnections
	connectionScreen *connectionScreen
	client           *core.Core
	runtime          *core.SessionRuntime
	workspace        string
	sessionID        string
	// bindingGeneration disambiguates delayed work across A→B→A session switches.
	bindingGeneration uint64
	boundContext      context.Context
	boundCancel       context.CancelFunc
	sessionTitle      string
	// pendingTitle holds a /title value chosen before the draft session exists.
	pendingTitle        string
	currentModel        string
	currentModelProfile string
	// pendingModelProfile holds a model profile chosen before the draft session
	// exists; it is applied when the first message creates the session.
	pendingModelProfile                   string
	permissionMode                        core.PermissionMode
	pendingPermission                     core.PermissionMode
	planPermission, pendingPlanPermission core.PermissionMode
	rewindPreview                         rewind.Preview
	planMode                              bool
	width                                 int
	height                                int
	overlayMaxRows                        int
	layoutReady                           bool
	viewport                              viewport.Model
	entries                               []TranscriptEntry
	// Input line, autocomplete, prompt history, selection and copy feedback.
	input                  composerState
	terminalTitle          *terminalTitleManager
	attentionInitialized   bool
	attentionDecisionShown bool
	attentionExecutions    map[string]struct{}
	unseenCompletion       string
	roundsCollapsedByUser  bool
	scrolledUp             bool
	activeQuestion         *ActiveQuestion
	questionDraftSaveMu    sync.Mutex
	activeApproval         *ActiveApproval
	activePlanReview       *ActivePlanReview
	activeRecovery         *ActiveRecovery
	activeToolRecovery     *ActiveToolRecovery
	pausedCheckpoint       *PausedCheckpoint

	// Task run state: flags, Core task snapshot, queue, streaming buffers.
	run runState

	// Rendered transcript blocks and their stale markers.
	view viewCache

	// Token usage, context window, compaction and generation speed.
	usage sessionUsage

	reasoningEffort string
	fastMode        bool

	agentMetrics map[string]*agentRuntimeMetrics

	// Overlays (shortcuts, pickers, sessions, pager, diff) with exclusive focus.
	modals modalState

	// The effort picker is rendered after the task cards, so it never takes the
	// keyboard away from a pending question or approval.
	effortPicker       *ActiveEffortPicker
	orchestrator       core.OrchestratorSettings
	orchestratorPicker *orchestratorPicker

	settingsStore *settings.Store
}

func newTUIModel(client *core.Core, runtime *core.SessionRuntime, sessionID string) *tuiModel {
	comp := textarea.New()
	comp.Placeholder = ""
	comp.Prompt = "› "
	comp.ShowLineNumbers = false
	comp.DynamicHeight = true
	comp.MinHeight = 1
	comp.MaxHeight = 5
	// A real terminal cursor anchors IME candidate windows during stream redraws.
	comp.SetVirtualCursor(false)
	comp.Focus()

	vp := viewport.New(viewport.WithWidth(80), viewport.WithHeight(20))
	vp.SoftWrap = true

	workspace := ""
	currentModel := ""
	if client != nil {
		workspace = client.Workspace()
		currentModel = client.ModelForSession(context.Background(), sessionID)
	}
	m := &tuiModel{
		client: client, runtime: runtime, workspace: workspace, sessionID: sessionID,
		currentModel: currentModel, currentModelProfile: currentModel,
		reasoningEffort: settings.DefaultReasoningEffort,
		permissionMode:  core.PermissionWorkspace, planPermission: core.PermissionWorkspace,
		input:    composerState{composer: comp, scanner: filemention.NewScanner(workspace)},
		viewport: vp, entries: []TranscriptEntry{},
		view:         viewCache{transcriptDirty: true},
		run:          newRunState(),
		agentMetrics: map[string]*agentRuntimeMetrics{},
	}
	if client != nil && sessionID == "" {
		m.currentModelProfile = client.DefaultModelProfile()
	}
	m.bindingGeneration = 1
	m.boundContext, m.boundCancel = context.WithCancel(context.Background())
	m.ensureAgentMetrics("lead")
	if runtime != nil {
		if cursor, err := resumeEventCursor(context.Background(), runtime); err == nil {
			m.run.lastEventCursor = cursor
		} else {
			m.beginSessionRestore()
		}
	}
	if client != nil && sessionID != "" {
		if saved, err := client.GetSession(context.Background(), sessionID); err == nil {
			m.loadSessionSnapshot(saved)
		}
	}
	if sessionID == "" {
		m.refreshMainContextWindow()
	}
	m.applyThemeStyles()
	if runtime != nil {
		m.restoreRuntimeState(context.Background())
		m.run.resumedExecution = m.run.runningExecution
		m.checkPendingState(context.Background())
	}
	return m
}

// replaceSessionBinding cancels host-side waits for the old runtime and creates
// a fresh context. Cancelling WaitTurn does not cancel the Core execution.
func (m *tuiModel) replaceSessionBinding() {
	if m.boundCancel != nil {
		m.boundCancel()
	}
	m.bindingGeneration++
	m.boundContext, m.boundCancel = context.WithCancel(context.Background())
}

func (m *tuiModel) matchesBinding(generation uint64) bool {
	return generation == 0 || generation == m.bindingGeneration
}

// loadSessionSnapshot restores the session-owned transcript, prompt history, and usage state.
func (m *tuiModel) loadSessionSnapshot(saved core.Session) {
	m.permissionMode, m.planPermission = settings.PermissionPresets(saved.Settings)
	m.pendingPlanPermission = ""
	if saved.Settings.PermissionMode != "" {
		m.permissionMode = core.PermissionMode(saved.Settings.PermissionMode)
	}
	m.pendingPermission = ""
	m.sessionTitle = saved.Title
	if strings.TrimSpace(m.sessionTitle) == "" {
		m.sessionTitle = deriveSessionTitleFromEntries(transcriptFromHistory(saved.History))
	}
	m.currentModelProfile = saved.Settings.ModelProfile
	if strings.TrimSpace(m.currentModelProfile) == "" {
		m.currentModelProfile = m.currentModel
	}
	m.reasoningEffort = saved.Settings.ReasoningEffort
	m.fastMode = saved.Settings.FastMode
	m.orchestrator = saved.Settings.Orchestrator
	if m.reasoningEffort == "" {
		m.reasoningEffort = settings.DefaultReasoningEffort
	}
	m.usage.applyTotals(saved.SessionUsage)
	for _, record := range saved.UsageRequests {
		m.run.countUsage(record.ExecutionID, record.AgentID, record.RequestID, record.RequestAttempt)
	}
	m.usage.resetCompaction()
	m.usage.clearLastRequest()
	m.usage.setContextWindow(m.resolvedWindow(saved.Settings))
	contextWindowConfigured := m.usage.contextWindow > 0
	if last, ok := latestLeadUsageRecord(saved.UsageRequests); ok && (last.ModelProfile == "" || last.ModelProfile == m.activeProfile()) {
		window := int64(0)
		if !contextWindowConfigured {
			window = last.ContextWindow
		}
		m.usage.applyLeadRequest(last.Usage.InputTokens, last.Usage.InputTokensDetails.CachedTokens,
			last.EstimatedInputTokens, window, last.RequestID, last.RequestAttempt, last.RequestChanges)
	} else if m.client != nil && len(saved.History) > 0 {
		m.usage.estimatedInputTokens, _ = m.client.EstimateSessionContext(saved, m.activeProfile())
	}
	if m.usage.contextWindow <= 0 {
		m.usage.setContextWindow(m.modelProfileContextWindow(m.activeProfile()))
	}
	m.restoreTranscript(saved)
}

func (m *tuiModel) restoreTranscript(saved core.Session) {
	m.entries = transcriptFromHistory(saved.History)
	if m.entries == nil {
		m.entries = []TranscriptEntry{}
	}
	m.seedAgentMetrics(saved)
	m.input.history = nil
	for _, entry := range m.entries {
		if entry.Kind == KindUser && entry.Text != "" {
			m.input.history = append(m.input.history, entry.Text)
		}
	}
	m.input.historyIndex = len(m.input.history)
	m.input.historyDraft = ""
	m.view.invalidateBlocks()
	m.refreshViewportContent()
}

func (m *tuiModel) resolvedWindow(s core.SessionSettings) int64 {
	var role *int64
	if m.orchestrator.Enabled {
		role = m.orchestrator.Lead(m.planMode).ContextWindow
	}
	var defaults core.ContextDefaults
	if m.client != nil {
		defaults = m.client.ProjectContextDefaults()
	}
	return defaults.WindowFor(m.modelProfileContextWindow(m.activeProfile()), s.ContextWindow, role)
}

func (m *tuiModel) refreshMainContextWindow() {
	m.selectMainSpeed()
	var saved core.Session
	if m.client != nil && m.sessionID != "" {
		saved, _ = m.client.GetSession(context.Background(), m.sessionID)
	}
	previous := m.usage.contextWindow
	m.usage.setContextWindow(m.resolvedWindow(saved.Settings))
	if saved.ID != "" && !m.run.running {
		main := m.ensureAgentMetrics("lead")
		if main.ModelProfile != m.activeProfile() || previous != m.usage.contextWindow {
			if n, err := m.client.EstimateSessionContext(saved, m.activeProfile()); err == nil {
				m.usage.clearLastRequest()
				m.usage.estimatedInputTokens = n
				d := m.compactionDefaults(saved.Settings)
				if w := m.usage.contextWindow; w > 0 && n > 0 && d.AutoCompact && n >= compactionThresholdTokens(w, d.ReserveOutputTokens, d.AutoCompactThreshold) {
					m.addSystemEntry(fmt.Sprintf("Estimated history %s · %s context · will compact before sending.", formatTokens(n), formatTokens(w)))
				}
			}
		}
	}
	if main := m.ensureAgentMetrics("lead"); main != nil {
		main.ContextWindow = m.usage.contextWindow
		main.ModelProfile = m.activeProfile()
		main.Model = m.currentModel
	}
}

// resetSessionState clears data that belongs to the previous session before a new snapshot is applied.
func (m *tuiModel) resetSessionState() {
	m.rewindPreview = rewind.Preview{}
	m.input.composer.Placeholder = ""
	m.sessionTitle = ""
	m.currentModel = ""
	m.currentModelProfile = ""
	m.usage.reset()
	m.run.reset()
	m.reasoningEffort = ""
	m.fastMode = false
	m.entries = []TranscriptEntry{}
	m.input.history = nil
	m.input.historyIndex = 0
	m.input.historyDraft = ""
	m.activeQuestion = nil
	m.activeApproval = nil
	m.activePlanReview = nil
	m.effortPicker = nil
	m.orchestratorPicker = nil
	m.orchestrator = core.OrchestratorSettings{}
	m.activeRecovery = nil
	m.activeToolRecovery = nil
	m.pausedCheckpoint = nil
	m.attentionDecisionShown = false
	m.attentionExecutions = nil
	m.unseenCompletion = ""
	m.agentMetrics = map[string]*agentRuntimeMetrics{}
	m.ensureAgentMetrics("lead")
	m.scrolledUp = false
	m.input.autocompleteOpen = false
	m.modals.close()
	m.view.invalidateBlocks()
}

// interactiveCardKind identifies the active non-modal interaction card.
type interactiveCardKind int

const (
	cardNone interactiveCardKind = iota
	cardRecovery
	cardToolRecovery
	cardApproval
	cardQuestion
	cardOrchestrator
	cardEffort
	cardPlanReview
)

// activeCardKind returns the single highest-priority interactive card currently active.
// Both model_view.go rendering and update_keys.go key dispatch MUST read this method
// to guarantee that what is displayed on screen is identical to what receives keyboard events.
func (m *tuiModel) activeCardKind() interactiveCardKind {
	if m == nil {
		return cardNone
	}
	switch {
	case m.activeRecovery != nil:
		return cardRecovery
	case m.activeToolRecovery != nil:
		return cardToolRecovery
	case m.activeApproval != nil:
		return cardApproval
	case m.activeQuestion != nil:
		return cardQuestion
	case m.orchestratorPicker != nil:
		return cardOrchestrator
	case m.effortPicker != nil:
		return cardEffort
	case m.activePlanReview != nil:
		return cardPlanReview
	default:
		return cardNone
	}
}

// restoreRuntimeState restores the current execution state for the bound session.
func (m *tuiModel) restoreRuntimeState(ctx context.Context) {
	if m.runtime == nil {
		return
	}
	state, err := m.runtime.State(ctx)
	if err != nil {
		return
	}
	m.restoreRuntimeSnapshot(state)
}

// currentReasoningEffort returns the configured reasoning effort for the current session.
func (m *tuiModel) currentReasoningEffort() string {
	if m.reasoningEffort != "" {
		return m.reasoningEffort
	}
	if m.client != nil && m.sessionID != "" {
		if saved, err := m.client.GetSession(context.Background(), m.sessionID); err == nil {
			if saved.Settings.ReasoningEffort != "" {
				return saved.Settings.ReasoningEffort
			}
		}
	}
	return settings.DefaultReasoningEffort
}

// maxParallelAgents returns the maximum configured parallel subagent count.
func (m *tuiModel) maxParallelAgents() int {
	if m.client != nil {
		return m.client.MaxParallelAgents()
	}
	return 0
}

func (m *tuiModel) delegationExecution() core.ExecutionOptions {
	switch m.run.taskSnapshot.Status {
	case core.TaskRunning, core.TaskQueued, core.TaskPaused:
		if m.run.taskSnapshot.TaskID != "" {
			return m.run.taskSnapshot.Execution
		}
	}
	if m.client != nil {
		return m.client.ExecutionDefaults()
	}
	return core.ExecutionOptions{}
}

func (m *tuiModel) delegationEnabled() bool {
	limits := m.delegationExecution()
	return limits.MaxTeamChildrenPerAgent > 0 && limits.MaxTeamDepth > 0
}

func (m *tuiModel) delegationLimitsLabel() string {
	limits := m.delegationExecution()
	status := "enabled"
	if !m.delegationEnabled() {
		status = "disabled"
	}
	return fmt.Sprintf("%s (parallel %d; children per agent %d; depth %d)", status,
		m.maxParallelAgents(), limits.MaxTeamChildrenPerAgent, limits.MaxTeamDepth)
}

func (m *tuiModel) getFileScanner() *filemention.Scanner {
	ws := m.workspace
	if ws == "" && m.client != nil {
		ws = m.client.Workspace()
	}
	return m.input.scannerFor(ws)
}

// currentModelDisplayName returns the user-friendly display name of the active model.
// If displayName is configured in the model profile, it returns displayName;
// otherwise it falls back to model name or profile name.
func (m *tuiModel) currentModelDisplayName() string {
	profile := m.activeProfile()
	cur := m.currentModel
	if cur == "" && m.client != nil {
		cur = m.client.ModelForSession(context.Background(), m.sessionID)
	}
	// Prefer the exact profile ID; model IDs may be shared by several profiles.
	// Example: both "deepseek-flash" and "anthropic-model" can run "deepseek-flash".
	lookup := strings.TrimSpace(profile)
	if lookup == "" {
		lookup = cur
	}
	if lookup == "" {
		return ""
	}
	if m.client != nil {
		profiles := m.client.ListModelProfiles()
		for _, p := range profiles {
			if strings.EqualFold(p.Profile, lookup) {
				return modelProfileLabel(p)
			}
		}
		for _, p := range profiles {
			if strings.EqualFold(p.Model, lookup) {
				return modelProfileLabel(p)
			}
		}
	}
	if internalProfile(lookup) {
		return "Unavailable model"
	}
	return lookup
}

// modelProfileLabel resolves the best display label for a model profile.
func modelProfileLabel(p core.ModelOption) string { return modelPickerLabel(p) }

// currentReasoningEffortLabel returns the effort level shown next to the model name.
func (m *tuiModel) currentReasoningEffortLabel() string {
	if m.orchestrator.Enabled {
		return effortLabel(m.orchestrator.Lead(m.planMode).Effort)
	}
	return strings.TrimSpace(m.currentReasoningEffort())
}

// desiredTerminalTitle computes the expected window/tab title as
// "<state marker><session title> | <workspace directory name>". The marker keeps
// long-running work visible in the tab or window title while the user is
// looking at another window.
func (m *tuiModel) desiredTerminalTitle() string {
	title := strings.TrimSpace(m.sessionTitle)
	if title == "" {
		title = strings.TrimSpace(deriveSessionTitleFromEntries(m.entries))
	}
	hasTitle := title != "" && title != "<untitled>"
	if !hasTitle {
		title = AppName
	}

	workspaceName := workspaceDirectoryName(m.workspace)
	if workspaceName == "" {
		if !hasTitle {
			return m.terminalStatePrefix() + AppName
		}
		workspaceName = AppName
	}
	return m.terminalStatePrefix() + title + " | " + workspaceName
}

// terminalStatePrefix renders the task state as plain words for the terminal title.
// Decisions take precedence over running work because they block the task.
func (m *tuiModel) terminalStatePrefix() string {
	switch {
	case m.needsUserDecision():
		return "waiting · "
	case m.run.running:
		return "running · "
	case m.usage.compacting:
		return "compacting · "
	case m.hasPausedTask():
		return "paused · "
	}
	return ""
}

func workspaceDirectoryName(workspace string) string {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return ""
	}
	cleaned := filepath.Clean(workspace)
	name := filepath.Base(cleaned)
	if name == "." || name == string(filepath.Separator) || filepath.Dir(cleaned) == cleaned {
		return ""
	}
	return name
}

func (m *tuiModel) applyThemeStyles() {
	th := activeTheme()
	bg := lipgloss.Color(th.CardBg)

	styles := textarea.DefaultLightStyles()
	styles.Focused.Base = lipgloss.NewStyle().Background(bg)
	styles.Focused.CursorLine = lipgloss.NewStyle().Background(bg)
	styles.Focused.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Background(bg).Bold(true)
	styles.Focused.Placeholder = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Background(bg)
	styles.Focused.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Background(bg)
	styles.Focused.EndOfBuffer = lipgloss.NewStyle().Background(bg)

	// High-contrast, clearly visible block cursor
	styles.Cursor.Color = lipgloss.Color(th.AccentBlue)
	styles.Cursor.Shape = tea.CursorBlock
	styles.Cursor.Blink = false

	styles.Blurred.Base = lipgloss.NewStyle().Background(bg)
	styles.Blurred.CursorLine = lipgloss.NewStyle().Background(bg)
	styles.Blurred.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Background(bg)
	styles.Blurred.Placeholder = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Background(bg)
	styles.Blurred.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Background(bg)
	styles.Blurred.EndOfBuffer = lipgloss.NewStyle().Background(bg)

	m.input.composer.SetStyles(styles)
}

func (m *tuiModel) Init() tea.Cmd {
	var refresh tea.Cmd
	if result := m.modelConnections.Refreshed; result != nil {
		refresh = func() tea.Msg { return catalogRefreshedMsg{err: <-result} }
	}
	return tea.Batch(refresh,
		textarea.Blink,
		tea.RequestBackgroundColor,
		m.subscribeRuntimeEvents(),
	)
}
