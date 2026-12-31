package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	core "github.com/afterlune/lune/app/internal/host"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/mcpnotice"
)

// handleRuntimeEvent processes incoming runtime events from Core.
func (m *tuiModel) handleRuntimeEvent(event core.Event) (tea.Model, tea.Cmd) {
	mod, cmd := m.processRuntimeEventNoRefresh(event)
	m = mod.(*tuiModel)
	if m.view.transcriptDirty || m.view.cachedDirty || m.trailingRoundViewChanged() {
		m.refreshViewportContent()
	} else if m.view.liveDirty {
		m.refreshViewportContent()
	}
	return m, cmd
}

// replaySafeDuringRestore reports events that only enrich the transcript while a
// freshly loaded session replays its durable events. Task state, usage and
// interaction cards come from the snapshot and Core state instead.
func replaySafeDuringRestore(kind core.EventKind) bool {
	switch kind {
	case core.EventToolSkipped, core.EventToolStarted, core.EventToolDetails, core.EventToolFinished,
		core.EventAgentStarted, core.EventAgentFinished, core.EventRuntimeStreamFailed:
		return true
	}
	return false
}

func (m *tuiModel) queuedItem(executionID string) *QueuedItem {
	for i := range m.run.queuedTurns {
		if m.run.queuedTurns[i].ExecutionID == executionID {
			return &m.run.queuedTurns[i]
		}
	}
	return nil
}

func (m *tuiModel) promoteInjectedInput(event core.Event) bool {
	entryIndex := -1
	for i := range m.entries {
		entry := &m.entries[i]
		if entry.Kind == KindQueued && entry.ToolCallID == event.InputExecutionID {
			entryIndex = i
			break
		}
	}
	if entryIndex < 0 {
		return false
	}
	if m.run.processing && m.run.runningExecution == event.ExecutionID {
		m.finalizeSteeredSegment()
	}
	entry := m.entries[entryIndex]
	entry.Kind = KindUser
	entry.ExecutionID = event.ExecutionID
	entry.ToolCallID = event.InputExecutionID
	m.entries = append(m.entries[:entryIndex], m.entries[entryIndex+1:]...)
	insertionIndex := len(m.entries)
	if !m.run.processing || m.run.runningExecution != event.ExecutionID {
		finalOutputID := assistantOutputIDForSegment(event.ExecutionID, m.run.streamSegment)
		finalPlanID := planOutputIDForSegment(event.ExecutionID, m.run.streamSegment)
		for i := range m.entries {
			if m.entries[i].ExecutionID == event.ExecutionID &&
				(m.entries[i].ID == finalOutputID || m.entries[i].ID == finalOutputID+"-after-plan" || m.entries[i].ID == finalPlanID) {
				insertionIndex = i
				break
			}
		}
	}
	m.entries = append(m.entries, TranscriptEntry{})
	copy(m.entries[insertionIndex+1:], m.entries[insertionIndex:])
	m.entries[insertionIndex] = entry
	for i := range m.run.queuedTurns {
		if m.run.queuedTurns[i].ExecutionID == event.InputExecutionID || event.QueueID != "" && m.run.queuedTurns[i].QueueID == event.QueueID {
			m.run.queuedTurns = append(m.run.queuedTurns[:i], m.run.queuedTurns[i+1:]...)
			break
		}
	}
	// Replay during a session restore must stay read-only: a replayed user turn
	// must not clear or reopen cards that belong to the live execution.
	if !m.run.restoringSession {
		m.activePlanReview = nil
	}
	m.view.invalidateBlocks()
	return true
}

func (m *tuiModel) processRuntimeEventNoRefresh(event core.Event) (tea.Model, tea.Cmd) {
	if event.Cursor > 0 {
		if event.Cursor <= m.run.lastEventCursor {
			return m, nil
		}
		m.run.lastEventCursor = event.Cursor
	}
	if m.run.restoringSession {
		// Recorded before any early return so a replay that keeps delivering never
		// trips the stall watchdog.
		m.run.noteRestoreProgress()
	}
	if event.Kind == core.EventRuntimeReplayComplete {
		m.run.streamReconnects = 0
		if m.run.streamOffline {
			m.run.streamOffline = false
			m.checkPendingState(context.Background())
			m.updateLayout()
		}
		if m.run.restoringSession {
			m.finishSessionRestore()
		}
		return m, nil
	}
	if m.run.restoringSession && event.Cursor == 0 {
		// Live-only events follow the replay marker in Core; keep this as a
		// defensive boundary for event sources that only expose live events.
		m.finishSessionRestore()
	}
	if m.run.restoringSession && event.Kind == core.EventRuntimeStreamFailed {
		m.finishSessionRestore()
	}
	if m.run.restoringSession && !replaySafeDuringRestore(event.Kind) {
		return m, nil
	}
	switch event.Kind {
	case core.EventExtension:
		if event.Extension != nil {
			if change, ok := mcp.DecodeOverrideChange(event.Extension.Extension, event.Extension.Type, event.Extension.Payload); ok {
				if message := mcpnotice.Format(change); message != "" {
					m.addSystemEntry(message)
				}
			}
		}
		return m, nil
	case core.EventToolSkipped, core.EventToolStarted, core.EventToolDetails, core.EventToolFinished:
		if (event.AgentID == "" || event.AgentID == "lead") && m.run.processing && !m.run.restoringSession {
			m.view.animateTools = true
		}
	case core.EventTaskFinished, core.EventTaskDiscarded, core.EventExternalWaitRequired,
		core.EventApprovalRequired, core.EventModelRecoveryRequired,
		core.EventToolRecoveryRequired:
		m.finishToolReveal()
	case core.EventModelStream:
		if event.Stream != nil && event.Stream.Delta != "" && (event.AgentID == "" || event.AgentID == "lead") && (event.Stream.Type == "text_delta" || event.Stream.Type == "") {
			purpose := strings.TrimSpace(event.Stream.Purpose)
			if isUserFacingStreamPurpose(purpose) {
				m.finishToolReveal()
			}
		}
	}
	switch event.Kind {
	case core.EventTaskQueued:
		if event.ExecutionID == "" || terminalTurn(m.run.terminalTurns[event.ExecutionID]) ||
			event.ExecutionID == m.run.runningExecution && m.run.taskSnapshot.Status == core.TaskRunning {
			return m, nil
		}
		if queued := m.queuedItem(event.ExecutionID); queued != nil {
			queued.QueueID = event.QueueID
			queued.ParentExecutionID = event.ParentExecutionID
		} else {
			m.run.queuedTurns = append(m.run.queuedTurns, QueuedItem{
				ExecutionID: event.ExecutionID, QueueID: event.QueueID,
				ParentExecutionID: event.ParentExecutionID,
			})
		}
		for i := range m.entries {
			if m.entries[i].Kind == KindQueued && m.entries[i].ToolCallID == "" {
				m.entries[i].ToolCallID = event.ExecutionID
				break
			}
		}
		m.view.invalidateLive()
		return m, nil
	case core.EventTaskInputInjected:
		if event.InputExecutionID == "" {
			return m, nil
		}
		if !m.promoteInjectedInput(event) {
			if m.run.pendingInjected == nil {
				m.run.pendingInjected = make(map[string]core.Event)
			}
			m.run.pendingInjected[event.InputExecutionID] = event
			m.view.invalidateLive()
		}
		return m, nil
	case core.EventExtension:
		if event.Extension != nil {
			if _, _, ok := goals.DecodeEvent(event.Extension.Extension, event.Extension.Type, event.Extension.Payload); ok {
				m.refreshGoal()
				m.view.invalidateLive()
				m.updateLayout()
			}
		}
		return m, nil
	case core.EventTaskStarted:
		execID := event.ExecutionID
		if execID == "" || terminalTurn(m.run.terminalTurns[execID]) {
			return m, nil
		}
		queuedIndex := -1
		for i := range m.run.queuedTurns {
			if m.run.queuedTurns[i].ExecutionID == execID {
				queuedIndex = i
				break
			}
		}
		queued := queuedIndex >= 0
		goalTurn := m.run.goal != nil && m.run.goal.Status == goals.StatusActive && m.runtime != nil
		if (queued || goalTurn) && execID != m.run.runningExecution {
			// TaskStarted can overtake the previous WaitTurn result. Pin a
			// provisional entry under the ID the receipt will update in place.
			if m.answer.held && m.liveAnswer() && m.run.runningExecution != "" {
				id := assistantOutputIDForSegment(m.run.runningExecution, m.run.streamSegment)
				m.upsertAssistantSegment(m.run.runningExecution, id, m.run.currentStreamText, 0)
				m.answer.entryID = id
			}
			m.endAnswerSegment()
			m.resetStreamReveal()
			m.run.resetStream()
			m.run.resetReasoning()
			m.run.streamSegment = 0
			m.view.invalidateLive()
		}
		if queued {
			m.run.queuedTurns = append(m.run.queuedTurns[:queuedIndex], m.run.queuedTurns[queuedIndex+1:]...)
			m.roundsCollapsedByUser = false
			for i := range m.entries {
				if m.entries[i].Kind == KindQueued && m.entries[i].ToolCallID == execID {
					m.entries[i].Kind = KindUser
					m.entries[i].ExecutionID = execID
					m.entries[i].ToolCallID = execID
					m.view.invalidateEntry(i)
					break
				}
			}
		}
		if !queued && !goalTurn && ((!m.run.processing && m.run.runningExecution != execID) || (m.run.runningExecution != "" && m.run.runningExecution != execID)) {
			return m, nil
		}
		if m.run.runningExecution == execID && m.run.taskSnapshot.TaskID == event.TaskID && m.run.processing {
			return m, m.waitForExecution(execID)
		}
		limits := core.ExecutionOptions{}
		if m.client != nil {
			limits = m.client.ExecutionDefaults()
		}
		nextTask := core.TaskState{
			TaskID: event.TaskID, ExecutionID: execID, Status: core.TaskRunning, Execution: limits,
		}
		if m.runtime != nil {
			if m.hasTerminalReceipt(execID) {
				return m, m.awaitExecutionResult(execID)
			}
			if view, err := m.runtime.ControlView(context.Background()); err == nil && view.State.Task.ExecutionID == execID {
				state := view.State
				nextTask = state.Task
				if state.Task.TaskID != event.TaskID || state.Task.Status != core.TaskRunning {
					m.restoreControlView(view)
					return m, m.waitForExecution(m.run.runningExecution)
				}
			}
		}
		if m.run.taskSnapshot.TaskID != "" && m.run.taskSnapshot.TaskID != event.TaskID {
			delete(m.run.awaitingTurns, execID)

		}
		m.run.taskSnapshot = nextTask
		m.run.processing = true
		m.run.runningExecution = execID
		m.run.spinnerTools = nil
		m.run.taskActivity = ""
		m.run.taskStartedAt = time.Now()
		main := m.ensureAgentMetrics("lead")
		main.Status = "Running"
		main.Activity = "Starting"
		main.StartedAt = m.run.taskStartedAt
		main.Duration = 0
		for i := len(m.entries) - 1; i >= 0; i-- {
			if m.entries[i].Kind == KindUser {
				main.Task = compactAgentTask(m.entries[i].Text)
				break
			}
		}
		if event.ContextWindow > 0 {
			main.ContextWindow = event.ContextWindow
			m.usage.setContextWindow(event.ContextWindow)
		}
		if event.ModelProfile != "" {
			main.ModelProfile = event.ModelProfile
			if !m.orchestrator.Enabled {
				m.currentModelProfile = event.ModelProfile
			}
		}
		if event.Model != "" {
			main.Model = event.Model
			main.selectSpeed(event.Provider, event.Model)
		}
		m.run.thinking = false
		m.view.invalidateLive()
		m.updateLayout()
		return m, m.waitForExecution(execID)

	case core.EventModelStream:
		if event.Stream == nil {
			return m, nil
		}
		// Ignore internal background stream purposes (e.g. memory extraction, compaction summary).
		purpose := strings.TrimSpace(event.Stream.Purpose)
		if !isUserFacingStreamPurpose(purpose) {
			return m, nil
		}
		if event.ExecutionID == "" || event.ExecutionID == m.run.runningExecution || (m.run.runningExecution == "" && event.ExecutionID == m.run.taskSnapshot.ExecutionID) {
			m.recordAgentStream(event)
		}
		// Isolate concurrent subagent streams from the lead assistant stream!
		agentID := strings.TrimSpace(event.AgentID)
		if agentID != "" && agentID != "lead" {
			m.upsertSubagentStream(event)
			return m, nil
		}

		switch event.Stream.Type {
		case "reasoning_delta":
			if m.run.reasoningStartTime.IsZero() {
				m.run.reasoningStartTime = time.Now()
			}
			m.run.thinking = true
			if event.Stream.Delta != "" {
				prev := len(m.run.currentReasoningText)
				m.run.appendReasoningDelta(event.Stream.Delta)
				m.onStreamDelta(prev, true, time.Now())
			}

		case "text_delta", "":
			if m.run.currentReasoningText != "" {
				m.flushReasoningEntry()
			}
			if event.Stream.Delta != "" {
				m.run.thinking = false
				if !m.acceptTextFrame(event) {
					return m, nil
				}
				prevLen := len(m.run.currentStreamText)
				m.run.appendStreamDelta(event.Stream.Delta)
				m.onStreamDelta(prevLen, false, time.Now())
			}
		}

	case core.EventAgentStarted:
		m.updateAgentEvent(event, true)
		m.upsertSubagentEntry(event.AgentID, event.AgentName, event.AgentRole, true, 0)

	case core.EventAgentFinished:
		m.settleSubagentStream(event.AgentID)
		m.updateAgentEvent(event, false)
		m.upsertSubagentEntry(event.AgentID, event.AgentName, event.AgentRole, false, 0)

	case core.EventToolStarted:
		agentID := strings.TrimSpace(event.AgentID)
		if agentID != "" && agentID != "lead" {
			if strings.EqualFold(event.Tool.Name, "select_tool_category") {
				return m, nil
			}
			m.recordAgentToolStarted(agentID, event.Tool.Name)
			m.recordSubagentToolStarted(agentID, event.AgentName, event.AgentRole, event.Tool.Name, string(event.Tool.Arguments))
			return m, nil
		}
		if strings.EqualFold(event.Tool.Name, "select_tool_category") {
			return m, nil
		}
		if !m.run.restoringSession {
			if m.run.spinnerTools == nil {
				m.run.spinnerTools = make(map[string]string)
			}
			m.run.spinnerTools[event.Tool.ID] = event.Tool.Name
			m.view.invalidateLive()
		}
		m.recordAgentToolStarted("lead", event.Tool.Name)

		rawArgs := string(event.Tool.Arguments)
		cmdText := formatToolSummary(event.Tool.Name, rawArgs, m.workspace)
		cmdOverride := ""
		outText := ""
		bg := commandBackgroundFromArgs(rawArgs)
		rawCmd := ""
		if isCommandToolName(event.Tool.Name) {
			rawCmd = commandRawFromArgs(rawArgs)
		}
		var changes []publictool.FileChange
		if event.Tool.Details != nil {
			outText = event.Tool.Details.Output
			changes = event.Tool.Details.Changes
			if event.Tool.Details.Command != nil {
				if event.Tool.Details.Command.Command.Background {
					bg = true
				}
				if c := strings.TrimSpace(event.Tool.Details.Command.Command.Command); c != "" {
					if isCommandToolName(event.Tool.Name) {
						rawCmd = event.Tool.Details.Command.Command.Command
						cmdOverride = formatCommandInline(rawCmd)
						cmdText = cmdOverride
					} else if isCommandControlToolName(event.Tool.Name) {
						cmdOverride = formatCommandInline(c)
						cmdText = cmdOverride
					}
				}
				if outText == "" {
					outText = event.Tool.Details.Command.Output
				}
			}
		}
		if !strings.Contains(rawCmd, "\n") {
			rawCmd = ""
		}
		callID := event.Tool.ID
		// Deduplicate if this tool call is already present in m.entries (e.g., from session history replay).
		if callID != "" {
			for i := len(m.entries) - 1; i >= 0; i-- {
				if m.entries[i].Kind == KindTool && m.entries[i].matchesTool(event) && m.entries[i].ToolCallID == callID {
					m.entries[i].ToolName = event.Tool.Name
					if cmdOverride != "" || hasToolSummaryArguments(event.Tool.Name, rawArgs, cmdText) {
						m.entries[i].ToolCommand = cmdText
					}
					if rawCmd != "" {
						m.entries[i].ToolRawCommand = rawCmd
					}
					if bg {
						m.entries[i].ToolBackground = true
					}
					if outText != "" {
						m.entries[i].ToolOutput = outText
					}
					if len(changes) > 0 {
						m.entries[i].ToolChanges = changes
					}
					if m.run.processing {
						m.entries[i].ToolRunning = true
						if m.entries[i].ToolStartedAt.IsZero() {
							m.entries[i].ToolStartedAt = time.Now()
						}
					}
					m.view.invalidateEntry(i)
					return m, nil
				}
			}
		}
		m.flushReasoningEntry()
		m.flushStreamTextEntry()
		m.run.thinking = false
		entry := TranscriptEntry{
			ID:               callID,
			ExecutionID:      event.ExecutionID,
			Kind:             KindTool,
			ToolInvocationID: event.Tool.InvocationID,
			ToolCallID:       callID,
			ToolName:         event.Tool.Name,
			Timestamp:        time.Now(),
			ToolCommand:      cmdText,
			ToolRawCommand:   rawCmd,
			ToolBackground:   bg,
			ToolRunning:      m.run.processing,
			ToolChanges:      changes,
			ToolOutput:       outText,
		}
		if entry.ToolRunning {
			entry.ToolStartedAt = time.Now()
		}
		m.beginRoundIfNeeded()
		m.entries = append(m.entries, entry)
		m.view.invalidateContent()

	case core.EventToolDetails, core.EventToolSkipped:
		skipped := event.Tool.Skipped || event.Kind == core.EventToolSkipped
		if strings.EqualFold(event.Tool.Name, "select_tool_category") {
			return m, nil
		}
		agentID := strings.TrimSpace(event.AgentID)
		if agentID != "" && agentID != "lead" {
			return m, nil
		}
		rawArgs := string(event.Tool.Arguments)
		cmdText := formatToolSummary(event.Tool.Name, rawArgs, m.workspace)
		cmdOverride := ""
		outText := ""
		bg := commandBackgroundFromArgs(rawArgs)
		rawCmd := ""
		if isCommandToolName(event.Tool.Name) {
			rawCmd = commandRawFromArgs(rawArgs)
		}
		var changes []publictool.FileChange
		if event.Tool.Details != nil {
			outText = event.Tool.Details.Output
			changes = event.Tool.Details.Changes
			if event.Tool.Details.Command != nil {
				if event.Tool.Details.Command.Command.Background {
					bg = true
				}
				if c := strings.TrimSpace(event.Tool.Details.Command.Command.Command); c != "" {
					if isCommandToolName(event.Tool.Name) {
						rawCmd = event.Tool.Details.Command.Command.Command
						cmdOverride = formatCommandInline(rawCmd)
					} else if isCommandControlToolName(event.Tool.Name) {
						cmdOverride = formatCommandInline(c)
					}
				}
				if outText == "" {
					outText = event.Tool.Details.Command.Output
				}
			}
		}
		if !strings.Contains(rawCmd, "\n") {
			rawCmd = ""
		}
		if cmdOverride != "" {
			cmdText = cmdOverride
		}
		hasSummary := hasToolSummaryArguments(event.Tool.Name, rawArgs, cmdText)
		if !skipped && !hasSummary && cmdOverride == "" && event.Tool.Details == nil && event.CommandExitCode == nil {
			return m, nil
		}

		targetID := event.Tool.ID
		if targetID == "" {
			targetID = event.CommandID
		}
		found := false
		for i := len(m.entries) - 1; i >= 0; i-- {
			if m.entries[i].Kind != KindTool || !m.entries[i].matchesTool(event) || !((targetID != "" && m.entries[i].ToolCallID == targetID) || (targetID == "" && m.entries[i].ToolName == event.Tool.Name)) {
				continue
			}
			m.entries[i].ToolName = event.Tool.Name
			if cmdOverride != "" || hasSummary {
				m.entries[i].ToolCommand = cmdText
			}
			if rawCmd != "" {
				m.entries[i].ToolRawCommand = rawCmd
			}
			if bg {
				m.entries[i].ToolBackground = true
			}
			if event.Tool.Details != nil {
				if outText != "" {
					m.entries[i].ToolOutput = outText
				}
				if len(changes) > 0 {
					m.entries[i].ToolChanges = changes
				}
			}
			if event.CommandExitCode != nil {
				m.entries[i].ToolExitCode = event.CommandExitCode
			}
			if skipped {
				m.entries[i].ToolSkipped = true
				m.entries[i].ToolRunning = false
			} else if event.Tool.Started {
				m.entries[i].ToolRunning = true
				if m.entries[i].ToolStartedAt.IsZero() {
					m.entries[i].ToolStartedAt = time.Now()
				}
			} else if event.Tool.Duration > 0 || event.Tool.Details != nil {
				m.entries[i].ToolRunning = false
			}
			if event.Tool.Duration > 0 {
				m.entries[i].ToolDuration = event.Tool.Duration
			}
			m.view.invalidateEntry(i)
			found = true
			break
		}
		if !found && !m.run.restoringSession {
			m.flushReasoningEntry()
			m.flushStreamTextEntry()
			m.run.thinking = false
			entry := TranscriptEntry{
				ToolSkipped:      skipped,
				ID:               targetID,
				ExecutionID:      event.ExecutionID,
				Kind:             KindTool,
				ToolInvocationID: event.Tool.InvocationID,
				ToolCallID:       targetID,
				ToolName:         event.Tool.Name,
				ToolCommand:      cmdText,
				ToolRawCommand:   rawCmd,
				ToolBackground:   bg,
				ToolOutput:       outText,
				ToolRunning:      event.Tool.Started,
				Timestamp:        time.Now(),
			}
			entry.ToolChanges = changes
			entry.ToolExitCode = event.CommandExitCode
			entry.ToolDuration = event.Tool.Duration
			if entry.ToolRunning {
				entry.ToolStartedAt = time.Now()
			}
			m.beginRoundIfNeeded()
			m.entries = append(m.entries, entry)
			m.view.invalidateContent()
		}

	case core.EventToolFinished:
		if strings.EqualFold(event.Tool.Name, "select_tool_category") {
			return m, nil
		}
		isFailed := event.ToolFailed()
		errText := event.Err
		if errText == "" && isFailed {
			errText = "tool failed"
		}
		agentID := strings.TrimSpace(event.AgentID)
		if agentID != "" && agentID != "lead" {
			m.recordAgentToolFinished(agentID, event.Tool.Name, errText)
			m.recordSubagentToolFinished(agentID, event.Tool.Name, event.Tool.Duration)
			return m, nil
		}
		delete(m.run.spinnerTools, event.Tool.ID)
		m.view.invalidateLive()
		m.recordAgentToolFinished("lead", event.Tool.Name, errText)
		for i := len(m.entries) - 1; i >= 0; i-- {
			if m.entries[i].Kind == KindTool && m.entries[i].matchesTool(event) && (m.entries[i].ToolCallID == event.Tool.ID || (event.Tool.ID == "" && m.entries[i].ToolName == event.Tool.Name)) {
				m.entries[i].ToolRunning = false
				m.entries[i].ToolOutcome = event.Tool.Outcome
				m.entries[i].ToolSkipped = event.Tool.Skipped
				m.entries[i].ToolFailed = isFailed
				m.entries[i].ToolStatus = event.CommandStatus
				if event.CommandExitCode != nil {
					m.entries[i].ToolExitCode = event.CommandExitCode
				}
				if event.Tool.Duration > 0 {
					m.entries[i].ToolDuration = event.Tool.Duration
				}
				if event.Tool.Details != nil {
					if event.Tool.Details.Output != "" {
						m.entries[i].ToolOutput = event.Tool.Details.Output
					} else if event.Tool.Details.Command != nil && event.Tool.Details.Command.Output != "" {
						m.entries[i].ToolOutput = event.Tool.Details.Command.Output
					}
					if len(event.Tool.Details.Changes) > 0 {
						m.entries[i].ToolChanges = event.Tool.Details.Changes
					}
				}
				m.view.invalidateEntry(i)
				break
			}
		}

	case core.EventContextCompaction:
		if event.Compaction != nil {
			d := *event.Compaction
			if d.Stage != "started" && m.usage.compacting && m.usage.compactionTask != "" && event.TaskID != m.usage.compactionTask {
				return m, nil
			}
			if d.Stage == "failed" && d.Reason != "manual" && event.ExecutionID != "" {
				m.usage.finishCompaction(0)
				m.ensureAgentMetrics("lead").Activity = "Thinking"
				reason := d.FailureReason
				if reason == "" {
					reason = "could not compact this session"
				}
				estimate := fmt.Sprintf("%d", d.BeforeTokens)
				if m.usage.contextWindow > 0 {
					estimate += fmt.Sprintf(" / %d", m.usage.contextWindow)
				}
				m.recordTaskFailure(event.ExecutionID, fmt.Sprintf("context compaction · %s · estimated %s tokens · %s", event.Model, estimate, reason))
			} else {
				m.handleCompactionEvent(event)
			}
		}

	case core.EventExternalWaitRequired:
		if event.Tool.InvocationID != "" && event.Tool.Outcome == "waiting" {
			for i := len(m.entries) - 1; i >= 0; i-- {
				entry := &m.entries[i]
				if entry.Kind == KindTool && entry.matchesTool(event) && entry.ToolRunning {
					delete(m.run.spinnerTools, event.Tool.ID)
					entry.ToolRunning = false
					entry.ToolOutcome = event.Tool.Outcome
					m.view.invalidateEntry(i)
					break
				}
			}
		}
		if event.ExternalWait == nil || event.ExternalWait.Kind != askuser.WaitKind {
			return m, nil
		}
		if m.staleTaskAttempt(event.ExecutionID, event.TaskID) {
			return m, nil
		}
		if request, ok := askuser.RequestFromExternalWait(*event.ExternalWait); ok {
			if request.ExecutionID == "" {
				request.ExecutionID = event.ExecutionID
			}
			if m.run.questionSubmissions[m.questionKey(request)] != 0 {
				return m, nil
			}
		}
		m.checkPendingState(context.Background())
		if m.activeQuestion != nil && !m.activeQuestion.Submitting {
			m.run.thinking = false
			m.run.processing = false
		}
		m.view.invalidateLive()
		m.updateLayout()

	case core.EventApprovalRequired:
		m.run.thinking = false
		m.checkPendingState(context.Background())
		m.view.invalidateLive()
		m.updateLayout()

	case core.EventApprovalCancelled:
		if m.activeApproval != nil && m.activeApproval.Request.ID == event.ApprovalID {
			m.activeApproval = nil
			m.updateLayout()
		}

	case core.EventUsage:
		update := event.UsageUpdate
		if update == nil || update.Session.Requests <= m.usage.requests {
			return m, nil
		}
		m.usage.applyTotals(update.Session)
		record := update.Record
		current := record.ExecutionID == "" || record.ExecutionID == m.run.runningExecution || m.run.runningExecution == "" && record.ExecutionID == m.run.taskSnapshot.ExecutionID
		if strings.TrimSpace(record.AgentID) != "" || isLeadMainUsage(record.AgentID, record.Purpose) {
			m.recordAgentUsage(update, current)
		}
		if current && (record.Usage.InputTokens > 0 || record.EstimatedInputTokens > 0) && isLeadMainUsage(record.AgentID, record.Purpose) {
			m.usage.applyLeadRequest(record.Usage, record.EstimatedInputTokens, record.ContextWindow, record.RequestID, record.RequestAttempt, record.RequestChanges)
		}

	case core.EventModelRecoveryRequired:
		if event.ModelFailure != nil && event.ModelFailure.Automatic {
			m.pausedCheckpoint = nil
			m.run.resetStream()
			m.run.resetReasoning()
			m.resetStreamReveal()
		}
		m.run.thinking = false
		m.run.processing = false
		m.checkPendingState(context.Background())
		m.view.invalidateLive()
		m.updateLayout()
		if m.activeRecovery != nil && !m.activeRecovery.RetryNotBefore.IsZero() {
			return m, tickClock()
		}

	case core.EventToolRecoveryRequired:
		m.run.thinking = false
		m.run.processing = false
		m.checkPendingState(context.Background())
		m.view.invalidateLive()
		m.updateLayout()

	case core.EventRuntimeStreamFailed:
		if event.Err != "" {
			m.addSystemEntry("Runtime stream error: " + event.Err)
		}
		m.view.invalidateLive()
		m.updateLayout()
		return m, m.reconnectRuntimeEventStream()

	case core.EventModelRecoveryResumed:
		m.activeRecovery = nil
		m.pausedCheckpoint = nil
		m.run.processing = true
		m.view.invalidateLive()
		m.updateLayout()

	case core.EventTaskFinished:
		if m.staleTaskAttempt(event.ExecutionID, event.TaskID) {
			return m, nil
		}
		m.settleTerminalTurn(event.ExecutionID, event.Status)
		m.finishTurnEvent(event)
		return m, m.waitForExecution(event.ExecutionID)

	case core.EventTaskDiscarded:
		m.settleTerminalTurn(event.ExecutionID, core.TaskDiscarded)
		if event.ExecutionID != "" && m.run.runningExecution != "" && event.ExecutionID != m.run.runningExecution {
			return m, nil
		}
		m.run.thinking = false
		m.run.processing = false
		m.run.spinnerTools = nil
		m.run.taskActivity = ""
		main := m.ensureAgentMetrics("lead")
		main.Status = "Cancelled"
		main.Activity = "Cancelled"
		if !main.StartedAt.IsZero() {
			main.Duration = time.Since(main.StartedAt)
		}
		m.pausedCheckpoint = nil
		m.activeRecovery = nil
		m.activeToolRecovery = nil
		m.endAnswerSegment()
		m.run.resetStream()
		m.run.resetReasoning()
		m.view.invalidateLive()
		m.markRunningSubagentsAndToolsDone()
		m.view.invalidateLive()
		m.updateLayout()
	}

	return m, nil
}

func isUserFacingStreamPurpose(purpose string) bool {
	return purpose == "" || purpose == string(core.UsagePurposeMain) || purpose == "subagent"
}

func (entry TranscriptEntry) matchesTool(event core.Event) bool {
	if entry.ExecutionID != "" && event.ExecutionID != "" && entry.ExecutionID != event.ExecutionID {
		return false
	}
	return entry.ToolInvocationID == "" || event.Tool.InvocationID == "" || entry.ToolInvocationID == event.Tool.InvocationID
}

// Sequence numbers are local to an attempt. A hole calls for a snapshot,
// never concatenation of a suffix onto a different or incomplete reply.
func (m *tuiModel) acceptTextFrame(event core.Event) bool {
	stream := event.Stream
	if stream.StreamID == "" || stream.Sequence == 0 {
		return true
	}
	if !m.run.processing || event.ExecutionID != m.run.runningExecution || (m.run.taskSnapshot.TaskID != "" && event.TaskID != "" && event.TaskID != m.run.taskSnapshot.TaskID) {
		return false
	}
	if m.run.streamID != stream.StreamID {
		m.resetStreamReveal()
		m.run.resetStream()
		m.run.streamID = stream.StreamID
	}
	if stream.Sequence <= m.run.streamSequence {
		return false
	}
	if stream.Sequence != m.run.streamSequence+1 {
		if m.runtime != nil {
			if v, err := m.runtime.View(m.boundContext); err == nil {
				m.applyDraft(v.Draft)
			}
		}
		return false
	}
	m.run.streamSequence = stream.Sequence
	return true
}
