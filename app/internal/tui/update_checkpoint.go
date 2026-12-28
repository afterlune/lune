package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	tea "charm.land/bubbletea/v2"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
)

// interruptRunningTask ends an ongoing execution and records a terminal fence so
// a delayed pause event cannot recreate its checkpoint in the transcript.
func (m *tuiModel) interruptRunningTask() (tea.Model, tea.Cmd) {
	if !m.run.processing || m.run.runningExecution == "" {
		return m, nil
	}
	execID := m.run.runningExecution
	if m.runtime != nil {
		accepted, err := m.runtime.Interrupt(m.boundContext, execID)
		if err != nil {
			m.addSystemEntry("Failed to interrupt task: " + err.Error())
			return m, nil
		}
		if !accepted {
			return m, nil
		}
	}
	goalExecution := m.run.goal != nil && m.run.goal.Status == "active"
	if !goalExecution {
		if m.run.interruptedExecutions == nil {
			m.run.interruptedExecutions = make(map[string]struct{})
		}
		m.run.interruptedExecutions[execID] = struct{}{}
	}

	if m.run.currentReasoningText != "" {
		dur := time.Since(m.run.reasoningStartTime)
		m.entries = append(m.entries, TranscriptEntry{
			Kind:              KindReasoning,
			Text:              m.run.currentReasoningText,
			ReasoningDuration: dur,
			ReasoningExpanded: false,
			Timestamp:         time.Now(),
		})
		m.run.resetReasoning()
		m.run.reasoningStartTime = time.Time{}
		m.view.invalidateBlocks()
	}
	if m.run.currentStreamText != "" {
		id := m.nextEntryID("asst")
		if m.liveAnswer() {
			m.answer.entryID = id
		}
		m.entries = append(m.entries, TranscriptEntry{
			ID:        id,
			Kind:      KindAssistant,
			Text:      m.run.currentStreamText,
			Timestamp: time.Now(),
		})
		m.run.resetStream()
		m.resetStreamReveal()
		m.view.invalidateBlocks()
	}

	toolCount := 0
	for i := len(m.entries) - 1; i >= 0; i-- {
		if m.entries[i].Kind == KindUser {
			break
		}
		if m.entries[i].Kind == KindTool {
			toolCount++
		}
	}

	m.run.processing = false
	m.run.thinking = false
	m.settleAllSubagentStreams()
	m.run.compactInFlight = false
	m.run.compactionQuitRequested = false
	m.usage.resetCompaction()
	m.pausedCheckpoint = nil

	notice := "• Task interrupted."
	if toolCount > 0 {
		notice = fmt.Sprintf("• Task interrupted (%d tool step(s) completed).", toolCount)
	}
	m.addSystemEntry(notice)
	m.refreshViewportContent()
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) workspaceStateDir() string {
	if m.client != nil && m.client.StateDir() != "" {
		return m.client.StateDir()
	}
	if m.workspace == "" {
		return ""
	}
	dir, err := workspacefs.StateDir(m.workspace)
	if err != nil {
		return ""
	}
	return dir
}

// archivePlan persists the raw markdown content of an approved plan to
// <stateDir>/plans/ and returns the archived path.
func archivePlan(stateDir, planText string) (string, error) {
	if stateDir == "" || planText == "" {
		return "", nil
	}
	plansDir := filepath.Join(stateDir, "plans")
	if err := os.MkdirAll(plansDir, 0700); err != nil {
		return "", err
	}
	filename := fmt.Sprintf("plan-%s.md", time.Now().Format("20060102-150405"))
	targetPath := filepath.Join(plansDir, filename)
	if err := os.WriteFile(targetPath, []byte(planText), 0600); err != nil {
		return "", err
	}
	return targetPath, nil
}

// planArchiveCmd archives the approved plan in the background so the write never
// blocks the update goroutine.
func planArchiveCmd(stateDir, planText string) tea.Cmd {
	if stateDir == "" || planText == "" {
		return nil
	}
	return func() tea.Msg {
		path, err := archivePlan(stateDir, planText)
		return planArchivedMsg{path: path, err: err}
	}
}

// handlePlanArchived reports an accepted plan archive.
func (m *tuiModel) handlePlanArchived(msg planArchivedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.addSystemEntry("Could not archive the plan: " + msg.err.Error())
	} else if msg.path != "" {
		m.addSystemEntry(fmt.Sprintf("Archived plan: `%s`.", msg.path))
	}
	m.updateLayout()
	return m, nil
}
