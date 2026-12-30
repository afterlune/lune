package tui

import (
	"slices"

	core "github.com/afterlune/lune/app/internal/host"
)

func terminalTurn(status core.TaskStatus) bool {
	switch status {
	case core.TaskCompleted, core.TaskFailed, core.TaskCancelled, core.TaskDiscarded:
		return true
	}
	return false
}

// Keep the terminal identity until the session changes. An older submission
// acknowledgement or queue event can arrive after the terminal result.
func (m *tuiModel) settleTerminalTurn(executionID string, status core.TaskStatus) {
	if executionID == "" || !terminalTurn(status) {
		return
	}
	if m.run.terminalTurns == nil {
		m.run.terminalTurns = make(map[string]core.TaskStatus)
	}
	m.run.terminalTurns[executionID] = status
	delete(m.run.interruptedExecutions, executionID)
	delete(m.run.pendingInjected, executionID)
	m.run.queuedTurns = slices.DeleteFunc(m.run.queuedTurns, func(item QueuedItem) bool {
		return item.ExecutionID == executionID
	})
	for i := range m.entries {
		entry := &m.entries[i]
		if entry.Kind != KindQueued || entry.ToolCallID != executionID && entry.ExecutionID != executionID {
			continue
		}
		entry.ExecutionID = executionID
		if status == core.TaskDiscarded || status == core.TaskCancelled {
			entry.Kind = KindSystem
		} else {
			entry.Kind = KindUser
		}
		m.view.invalidateEntry(i)
	}
}

func (m *tuiModel) reconcileQueue(state core.RuntimeState, finishing string) {
	previous := m.run.queuedTurns
	m.run.queuedTurns = nil
	for _, item := range state.Queue {
		if item.Resuming || item.ExecutionID == finishing || terminalTurn(m.run.terminalTurns[item.ExecutionID]) ||
			item.Status == string(core.TaskPaused) || item.ExecutionID == state.Task.ExecutionID && state.Task.Status == core.TaskRunning {
			continue
		}
		queued := QueuedItem{ExecutionID: item.ExecutionID, QueueID: item.QueueID}
		for _, old := range previous {
			if old.ExecutionID == item.ExecutionID {
				queued.ParentExecutionID = old.ParentExecutionID
				break
			}
		}
		m.run.queuedTurns = append(m.run.queuedTurns, queued)
	}
	for executionID := range m.run.interruptedExecutions {
		if (state.Task.Status != core.TaskRunning || state.Task.ExecutionID != executionID) && m.queuedItem(executionID) == nil {
			delete(m.run.interruptedExecutions, executionID)
		}
	}
}
