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
	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/internal/filemention"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/resume"
	"github.com/afterlune/lune/app/internal/rewind"
	"github.com/afterlune/lune/app/internal/settings"
)

// AutocompleteMode distinguishes between slash command suggestions and @ file mentions.
type AutocompleteMode int

const (
	AutocompleteModeCommand AutocompleteMode = iota
	AutocompleteModeFile
)

type tuiModel struct {
	pendingDir       string
	analysisReturn   *analysisReturn
	launchLimit      core.PermissionMode
	sandboxDisabled  bool
	switchRequest    *resume.Switch
	spinner          spinnerState
	modelConnections ModelConnections
	connectionScreen *connectionScreen
	client           *core.Core
	mcp              MCPController
	commands         CommandController
	toolchains       settings.ToolchainController
	runtime          *core.SessionRuntime
	workspace        string
	sessionID        string
	// bindingGeneration disambiguates delayed work across A→B→A session switches.
	bindingGeneration uint64
	boundContext      context.Context
	boundCancel       context.CancelFunc
	sessionTitle      string
	// pendingTitle holds a /title value chosen before the draft session exists.
	pendingTitle                          string
	currentModel                          string
	currentModelProfile                   string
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
	// entrySeq makes transcript entry IDs unique even when the clock is coarse.
	entrySeq uint64
	// Input line, autocomplete, prompt history, selection and copy feedback.
	input                  composerState
	terminalTitle          *terminalTitleManager
	attentionInitialized   bool
	attentionDecisionShown bool
	attentionExecutions    map[string]struct{}
	unseenCompletion       string
	roundsCollapsedByUser  bool
	scrolledUp             bool
	answer                 answerScroll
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

	reasoningEffort             string
	fastMode                    bool
	sessionContextWindow        *int64
	sessionMaxOutputTokens      *int64
	sessionReserveOutput        *int64
	sessionAutoCompact          *bool
	sessionAutoCompactThreshold *float64

	agentMetrics map[string]*agentRuntimeMetrics

	// Overlays (shortcuts, pickers, sessions, pager, diff) with exclusive focus.
	modals modalState

	// The effort picker is rendered after the task cards, so it never takes the
	// keyboard away from a pending question or approval.
	effortPicker       *ActiveEffortPicker
	orchestrator       subagent.OrchestratorSettings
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
		if snapshot, err := runtime.View(context.Background()); err == nil {
			m.applySessionView(snapshot)
		} else {
			m.beginSessionRestore()
		}
	} else if client != nil && sessionID != "" {
		if saved, err := client.GetSession(context.Background(), sessionID); err == nil {
			m.loadSessionSnapshot(saved)
		}
	}
	if sessionID == "" {
		m.refreshMainContextWindow()
	}
	m.applyThemeStyles()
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

// nextEntryID returns a transcript entry ID unique within this model. A
// timestamp is not an identifier: consecutive time.Now calls can return the
// same value on Windows, and completion messages address entries by ID.
func (m *tuiModel) nextEntryID(prefix string) string {
	m.entrySeq++
	return fmt.Sprintf("%s-%d", prefix, m.entrySeq)
}

// loadSessionSnapshot restores the session-owned transcript, prompt history, and usage state.
func (m *tuiModel) loadSessionSnapshot(saved core.Session) {
	timeline, _ := saved.Timeline()
	m.loadTimeline(saved, timeline)
}

func (m *tuiModel) loadTimeline(saved core.Session, timeline []core.TimelineEntry) {
	entries := transcriptEntries(timeline)
	m.permissionMode, m.planPermission = settings.PermissionPresets(saved.Settings)
	m.pendingPlanPermission = ""
	if saved.Settings.PermissionMode != "" {
		m.permissionMode = core.PermissionMode(saved.Settings.PermissionMode)
	}
	m.pendingPermission = ""
	m.sessionTitle = saved.Title
	if strings.TrimSpace(m.sessionTitle) == "" {
		m.sessionTitle = deriveSessionTitleFromEntries(entries)
	}
	m.currentModelProfile = saved.Settings.ModelProfile
	if strings.TrimSpace(m.currentModelProfile) == "" {
		m.currentModelProfile = m.currentModel
	}
	m.reasoningEffort = saved.Settings.ReasoningEffort
	m.fastMode = saved.Settings.FastMode
	m.setSessionBudgetFields(saved.Settings)
	m.orchestrator, _ = subagent.OrchestratorFromSession(saved.Settings)

	m.usage.applyTotals(saved.SessionUsage)
	m.usage.resetCompaction()
	m.usage.clearLastRequest()
	m.usage.setContextWindow(m.resolvedWindow(saved.Settings))
	contextWindowConfigured := m.usage.contextWindow > 0
	if saved.ContextEstimate > 0 {
		m.usage.estimatedInputTokens = saved.ContextEstimate
	} else if last, ok := latestLeadUsageRecord(saved.UsageRequests); ok && (last.ModelProfile == "" || last.ModelProfile == m.activeProfile()) {
		window := int64(0)
		if !contextWindowConfigured {
			window = last.ContextWindow
		}
		m.usage.applyLeadRequest(last.Usage,
			last.EstimatedInputTokens, window, last.RequestID, last.RequestAttempt, last.RequestChanges)
	} else if m.client != nil && len(saved.History) > 0 {
		m.usage.estimatedInputTokens, _ = m.client.EstimateSessionContext(saved, m.activeProfile())
	}
	if m.usage.contextWindow <= 0 {
		m.usage.setContextWindow(m.modelProfileContextWindow(m.activeProfile()))
	}
	m.restoreEntries(saved, entries)
}

func (m *tuiModel) restoreTranscript(saved core.Session) {
	timeline, _ := saved.Timeline()
	m.restoreEntries(saved, transcriptEntries(timeline))
}

func (m *tuiModel) restoreEntries(saved core.Session, entries []TranscriptEntry) {
	m.entries = entries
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

func (m *tuiModel) setSessionBudgetFields(s core.SessionSettings) {
	if s.ContextWindow != nil {
		v := *s.ContextWindow
		m.sessionContextWindow = &v
	} else {
		m.sessionContextWindow = nil
	}
	if s.MaxOutputTokens != nil {
		v := *s.MaxOutputTokens
		m.sessionMaxOutputTokens = &v
	} else {
		m.sessionMaxOutputTokens = nil
	}
	if s.ReserveOutputTokens != nil {
		v := *s.ReserveOutputTokens
		m.sessionReserveOutput = &v
	} else {
		m.sessionReserveOutput = nil
	}
	if s.AutoCompact != nil {
		v := *s.AutoCompact
		m.sessionAutoCompact = &v
	} else {
		m.sessionAutoCompact = nil
	}
	if s.AutoCompactThreshold != nil {
		v := *s.AutoCompactThreshold
		m.sessionAutoCompactThreshold = &v
	} else {
		m.sessionAutoCompactThreshold = nil
	}
}

func (m *tuiModel) currentSessionBudgetSettings() core.SessionSettings {
	return core.SessionSettings{
		ContextWindow:        cloneInt64Ptr(m.sessionContextWindow),
		MaxOutputTokens:      cloneInt64Ptr(m.sessionMaxOutputTokens),
		ReserveOutputTokens:  cloneInt64Ptr(m.sessionReserveOutput),
		AutoCompact:          cloneBoolPtr(m.sessionAutoCompact),
		AutoCompactThreshold: cloneFloat64Ptr(m.sessionAutoCompactThreshold),
	}
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneFloat64Ptr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func (m *tuiModel) modelProfileMaxOutputTokens(profileID string) int64 {
	if m.client == nil || strings.TrimSpace(profileID) == "" {
		return 0
	}
	for _, profile := range m.client.ListModelProfiles() {
		if strings.EqualFold(profile.Profile, strings.TrimSpace(profileID)) {
			return profile.MaxOutputTokens
		}
	}
	return 0
}

func (m *tuiModel) resolvedWindow(s core.SessionSettings) int64 {
	ctxWin := s.ContextWindow
	if m.sessionID == "" && ctxWin == nil {
		ctxWin = m.sessionContextWindow
	}
	var defaults core.ContextDefaults
	if m.client != nil {
		defaults = m.client.ProjectContextDefaults()
	}
	modelCap := m.modelProfileContextWindow(m.activeProfile())
	if m.orchestrator.Enabled {
		if role := m.orchestrator.Lead(m.planMode).ContextWindow; role != nil && *role > 0 {
			return *role
		}
		if modelCap > 0 {
			return modelCap
		}
		return defaults.WindowFor(0)
	}
	return defaults.WindowFor(modelCap, ctxWin)
}

func (m *tuiModel) refreshMainContextWindow() {
	m.selectMainSpeed()
	var saved core.Session
	if m.client != nil && m.sessionID != "" {
		saved, _ = m.client.GetSession(context.Background(), m.sessionID)
	}
	previous := m.usage.contextWindow
	m.usage.setContextWindow(m.resolvedWindow(saved.Settings))
	if saved.ID != "" && !m.run.processing {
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
	m.sessionContextWindow = nil
	m.sessionMaxOutputTokens = nil
	m.sessionReserveOutput = nil
	m.sessionAutoCompact = nil
	m.sessionAutoCompactThreshold = nil
	m.entries = []TranscriptEntry{}
	m.input.history = nil
	m.input.historyIndex = 0
	m.input.historyDraft = ""
	m.activeQuestion = nil
	m.activeApproval = nil
	m.activePlanReview = nil
	m.effortPicker = nil
	m.orchestratorPicker = nil
	m.orchestrator = subagent.OrchestratorSettings{}
	m.activeRecovery = nil
	m.activeToolRecovery = nil
	m.pausedCheckpoint = nil
	m.attentionDecisionShown = false
	m.attentionExecutions = nil
	m.unseenCompletion = ""
	m.agentMetrics = map[string]*agentRuntimeMetrics{}
	m.ensureAgentMetrics("lead")
	m.scrolledUp = false
	m.answer = answerScroll{}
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
	if m == nil || m.run.streamOffline {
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
	view, err := m.runtime.ControlView(ctx)
	if err != nil {
		return
	}
	m.restoreControlView(view)
}

// currentReasoningEffort returns the configured reasoning effort for the current session.
func (m *tuiModel) currentReasoningEffort() string { return m.reasoningEffort }

// maxParallelAgents returns the maximum configured parallel subagent count.
func (m *tuiModel) maxParallelAgents() int {
	if m.client != nil {
		return m.client.MaxParallelAgents()
	}
	return 0
}

func (m *tuiModel) delegationLimits() (children, depth int) {
	if m.client == nil {
		return 0, subagent.DefaultMaxDepth
	}
	raw, ok := m.client.ExtensionConfig(subagent.ConfigKey)
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return 0, subagent.DefaultMaxDepth
	}
	cfg, err := subagent.DecodeConfig(raw)
	if err != nil {
		return 0, subagent.DefaultMaxDepth
	}
	return cfg.EffectiveChildren(), cfg.EffectiveDepth()
}

func (m *tuiModel) delegationEnabled() bool {
	children, depth := m.delegationLimits()
	return children > 0 && depth > 0
}

func (m *tuiModel) delegationLimitsLabel() string {
	children, depth := m.delegationLimits()
	status := "enabled"
	if children <= 0 || depth <= 0 {
		status = "disabled"
	}
	return fmt.Sprintf("%s (parallel %d; children per agent %d; depth %d)", status,
		m.maxParallelAgents(), children, depth)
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
	if m.run.processing && m.run.taskSnapshot.Model != "" {
		if m.run.taskSnapshot.ModelOverride != "" {
			return m.run.taskSnapshot.ModelOverride
		}
		return m.run.taskSnapshot.Model
	}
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
	if m.run.processing && m.run.taskSnapshot.ModelProfile != "" {
		return effortLabel(m.run.taskSnapshot.ReasoningEffort)
	}
	if m.orchestrator.Enabled {
		return effortLabel(m.orchestrator.Lead(m.planMode).Effort)
	}
	if m.reasoningEffort == "" {
		return "Auto"
	}
	return m.reasoningEffort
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

// terminalStatePrefix renders a compact task-state marker for the terminal title.
// Decisions take precedence over running work because they block the task.
func (m *tuiModel) terminalStatePrefix() string {
	switch {
	case m.needsUserDecision():
		return "? "
	case m.run.processing:
		return "● "
	case m.usage.compacting:
		return "↻ "
	case m.hasPausedTask():
		return "Ⅱ "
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

	styles := textarea.DefaultLightStyles()
	styles.Focused.Base = lipgloss.NewStyle()
	styles.Focused.CursorLine = lipgloss.NewStyle()
	styles.Focused.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Bold(true)
	styles.Focused.Placeholder = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted))
	styles.Focused.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary))
	styles.Focused.EndOfBuffer = lipgloss.NewStyle()

	// High-contrast, clearly visible block cursor
	styles.Cursor.Color = lipgloss.Color(th.AccentBlue)
	styles.Cursor.Shape = tea.CursorBlock
	styles.Cursor.Blink = false

	styles.Blurred.Base = lipgloss.NewStyle()
	styles.Blurred.CursorLine = lipgloss.NewStyle()
	styles.Blurred.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted))
	styles.Blurred.Placeholder = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted))
	styles.Blurred.Text = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary))
	styles.Blurred.EndOfBuffer = lipgloss.NewStyle()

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
