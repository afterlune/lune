package tui

import (
	"context"
	"encoding/json"
	"errors"
	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	core "github.com/afterlune/lune/app/internal/host"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/charmbracelet/x/ansi"
)

func TestToolSummaryUsesTransientArgumentsRegardlessOfEventOrder(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "internal", "tui", "model.go")
	rawArgs, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		t.Fatal(err)
	}

	durableStart := core.Event{
		Kind: core.EventToolStarted,
		Tool: core.ToolCall{ID: "read-call", Name: "read_file", Started: true},
	}
	liveStart := core.Event{
		Kind: core.EventToolDetails,
		Tool: core.ToolCall{ID: "read-call", Name: "read_file", Arguments: rawArgs, Started: true},
	}
	finished := core.Event{
		Kind: core.EventToolFinished,
		Tool: core.ToolCall{ID: "read-call", Name: "read_file", Duration: time.Second},
	}

	cases := []struct {
		name   string
		events []core.Event
	}{
		{name: "durable event first", events: []core.Event{durableStart, liveStart, finished}},
		{name: "live detail first", events: []core.Event{liveStart, durableStart, finished}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTUIModel(nil, nil, "tool-summary")
			m.workspace = workspace
			m.run.processing = true
			for _, event := range tc.events {
				mod, _ := m.handleRuntimeEvent(event)
				m = mod.(*tuiModel)
			}
			if len(m.entries) != 1 {
				t.Fatalf("expected one merged tool entry, got %d: %+v", len(m.entries), m.entries)
			}
			entry := m.entries[0]
			if entry.ToolCommand != "Read internal/tui/model.go" {
				t.Fatalf("expected workspace-relative read summary, got %q", entry.ToolCommand)
			}
			if entry.ToolArgs != "" {
				t.Fatalf("transient tool arguments should not be retained, got %q", entry.ToolArgs)
			}
			collapsed := ansi.Strip(renderRoundChildEntry(entry, 120))
			if !strings.Contains(collapsed, "Read internal/tui/model.go") || strings.Contains(collapsed, "Read read_file") {
				t.Fatalf("collapsed execution step should show the file path:\n%s", collapsed)
			}
		})
	}
}

func TestToolDetailsCommandOverridesArgumentSummary(t *testing.T) {
	m := newTUIModel(nil, nil, "tool-summary-command")
	m.run.processing = true
	m.handleRuntimeEvent(core.Event{
		Kind: core.EventToolDetails,
		Tool: core.ToolCall{
			ID:        "command-call",
			Name:      "run_command",
			Arguments: json.RawMessage(`{"command":"go test ./..."}`),
			Details: &publictool.ExecutionDetails{Command: &publictool.CommandOutput{
				Command: publictool.CommandInfo{Command: "go test ./..."},
			}},
			Started: true,
		},
	})
	if len(m.entries) != 1 || m.entries[0].ToolCommand != "go test ./..." {
		t.Fatalf("actual command detail should override the generated summary: %+v", m.entries)
	}
}

func TestBatchedQuestionNavigationAndResolution(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.width = 100
	m.height = 30

	m.activeQuestion = &ActiveQuestion{
		Request: askuser.Request{
			ID: "req-batch-1",
			Questions: []askuser.QuestionItem{
				{
					ID:       "q1",
					Question: "First Question?",
					Options: []askuser.QuestionOption{
						{Label: "Choice 1A", Description: "Desc 1A"},
						{Label: "Choice 1B", Description: "Desc 1B"},
					},
				},
				{
					ID:       "q2",
					Question: "Second Question?",
					Options: []askuser.QuestionOption{
						{Label: "Choice 2A", Description: "Desc 2A"},
						{Label: "Choice 2B", Description: "Desc 2B"},
					},
				},
				{
					ID:       "q3",
					Question: "Third Question?",
					Options: []askuser.QuestionOption{
						{Label: "Choice 3A", Description: "Desc 3A"},
					},
				},
			},
		},
	}

	// 1. Initial view: Question 1/3 (3 unanswered)
	rendered := renderQuestionPanel(m.activeQuestion, 100)
	if !strings.Contains(rendered, "Question 1/3 (3 unanswered)") {
		t.Fatalf("expected 'Question 1/3 (3 unanswered)', got: %s", rendered)
	}
	if !strings.Contains(rendered, "First Question?") {
		t.Fatalf("expected 'First Question?', got: %s", rendered)
	}

	// Down arrow to select Choice 1B
	mod, _ := m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown}))
	m = mod.(*tuiModel)
	if m.activeQuestion.currentDraft().Selected != 1 {
		t.Fatalf("expected Selected=1 for Choice 1B, got %d", m.activeQuestion.currentDraft().Selected)
	}

	// Press Enter to submit answer for question 1
	mod, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	m = mod.(*tuiModel)

	// Question 1 should be recorded in transcript entries
	if len(m.entries) != 1 || m.entries[0].Kind != KindQuestionAnswered || len(m.entries[0].AnsweredQuestions) != 1 || m.entries[0].AnsweredQuestions[0].Answer != "Choice 1B" {
		t.Fatalf("expected Question 1 answered with Choice 1B, got %+v", m.entries)
	}

	// Active question should now be at Question 2/3 (2 unanswered)
	if m.activeQuestion == nil || m.activeQuestion.CurrentIndex != 1 {
		t.Fatalf("expected ActiveQuestion at CurrentIndex=1, got %+v", m.activeQuestion)
	}
	rendered2 := renderQuestionPanel(m.activeQuestion, 100)
	if !strings.Contains(rendered2, "Question 2/3 (2 unanswered)") {
		t.Fatalf("expected 'Question 2/3 (2 unanswered)', got: %s", rendered2)
	}
	if !strings.Contains(rendered2, "Second Question?") {
		t.Fatalf("expected 'Second Question?', got: %s", rendered2)
	}

	// Press Enter to submit choice 2A for question 2
	mod, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	m = mod.(*tuiModel)
	if len(m.entries) != 1 || len(m.entries[0].AnsweredQuestions) != 2 || m.entries[0].AnsweredQuestions[1].Answer != "Choice 2A" {
		t.Fatalf("expected Question 2 merged into batch entry with Choice 2A, got %+v", m.entries)
	}

	// Active question should now be at Question 3/3 (1 unanswered)
	if m.activeQuestion == nil || m.activeQuestion.CurrentIndex != 2 {
		t.Fatalf("expected ActiveQuestion at CurrentIndex=2, got %+v", m.activeQuestion)
	}
	rendered3 := renderQuestionPanel(m.activeQuestion, 100)
	if !strings.Contains(rendered3, "Question 3/3 (1 unanswered)") {
		t.Fatalf("expected 'Question 3/3 (1 unanswered)', got: %s", rendered3)
	}

	// Press Enter to submit choice 3A for question 3
	mod, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	m = mod.(*tuiModel)

	// Keep the batch visible until Core acknowledges the submitted answers.
	if m.activeQuestion == nil || !m.activeQuestion.Submitting {
		t.Fatalf("expected activeQuestion to wait for submission acknowledgement")
	}
	if len(m.entries) != 1 || len(m.entries[0].AnsweredQuestions) != 3 {
		t.Fatalf("expected 1 grouped question batch entry with 3 answers, got %+v", m.entries)
	}
	renderedAnswered := ansi.Strip(renderEntry(m.entries[0], 100))
	if !strings.Contains(renderedAnswered, "Questions 3/3 answered") ||
		!strings.Contains(renderedAnswered, "Choice 1B") ||
		!strings.Contains(renderedAnswered, "Choice 2A") ||
		!strings.Contains(renderedAnswered, "Choice 3A") {
		t.Fatalf("expected grouped Questions 3/3 answered card, got:\n%s", renderedAnswered)
	}
}

func TestTurnFinishedPausedClearsRunningState(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.run.processing = true
	m.run.runningExecution = "exec-paused"
	m.run.thinking = true

	mod, _ := m.Update(turnFinishedMsg{
		sessionID: "test-sess",
		result: core.TurnResult{
			ExecutionID: "exec-paused",
			Status:      core.TaskPaused,
		},
	})
	m = mod.(*tuiModel)

	if m.run.processing {
		t.Errorf("expected m.run.processing to be false when turn is paused")
	}
	if m.run.thinking {
		t.Errorf("expected m.run.thinking to be false when turn is paused")
	}
	if m.run.runningExecution != "exec-paused" {
		t.Errorf("expected paused execution id to remain available for resolution, got %q", m.run.runningExecution)
	}
}

func TestRestoreRuntimeSnapshotIgnoresFinishedExecution(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.restoreRuntimeSnapshot(core.RuntimeState{Task: core.TaskState{
		ExecutionID: "finished-exec",
		Status:      core.TaskCompleted,
	}})
	if m.run.processing || m.run.runningExecution != "" {
		t.Fatalf("finished execution must not be treated as active: running=%v execution=%q", m.run.processing, m.run.runningExecution)
	}
}

func TestTaskStartedEventDoesNotReviveHistory(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	_, cmd := m.processRuntimeEventNoRefresh(core.Event{
		Kind:        core.EventTaskStarted,
		ExecutionID: "old-exec",
	})
	if m.run.processing || m.run.runningExecution != "" || cmd != nil {
		t.Fatalf("historical task start must not revive an idle session: running=%v execution=%q cmd=%v", m.run.processing, m.run.runningExecution, cmd != nil)
	}
}

func TestTurnCompletionEventAndWaiterDeduplicate(t *testing.T) {
	response := json.RawMessage(`{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Canonical response"}]}]}`)
	completion := core.Event{Kind: core.EventTaskFinished, ExecutionID: "exec-complete", Status: core.TaskCompleted}
	result := turnFinishedMsg{
		sessionID:   "test-sess",
		executionID: "exec-complete",
		result: core.TurnResult{
			ExecutionID: "exec-complete",
			Status:      core.TaskCompleted,
			Response:    response,
		},
	}

	for _, eventFirst := range []bool{true, false} {
		name := "waiter first"
		if eventFirst {
			name = "event first"
		}
		t.Run(name, func(t *testing.T) {
			m := newTUIModel(nil, nil, "test-sess")
			m.run.processing = true
			m.run.runningExecution = "exec-complete"
			m.run.taskStartedAt = time.Now().Add(-time.Second)
			m.entries = append(m.entries,
				TranscriptEntry{ID: "user-current", Kind: KindUser, Text: "answer"},
				TranscriptEntry{ID: "asst-123", ExecutionID: "exec-complete", Kind: KindAssistant, Text: "Tool preface"},
				TranscriptEntry{ID: "tool-1", ExecutionID: "exec-complete", Kind: KindTool, ToolCallID: "call-1", ToolName: "read_file"},
			)
			m.run.currentStreamText = "Latest draft"

			if eventFirst {
				m.finishTurnEvent(completion)
				m.finishTurn(result)
			} else {
				m.finishTurn(result)
				m.finishTurnEvent(completion)
			}
			m.finishTurnEvent(completion)
			m.finishTurn(result)

			var assistant []TranscriptEntry
			for _, entry := range m.entries {
				if entry.Kind == KindAssistant && entry.ExecutionID == "exec-complete" {
					assistant = append(assistant, entry)
				}
			}
			if len(assistant) != 2 || assistant[0].Text != "Tool preface" || assistant[1].Text != "Canonical response" {
				t.Fatalf("expected tool preface and one canonical assistant response, got %+v", assistant)
			}
			if m.run.processing || m.run.currentStreamText != "" {
				t.Fatalf("expected completion to clear live turn state, running=%v stream=%q", m.run.processing, m.run.currentStreamText)
			}
		})
	}
}

func TestPlanCompletionEventDefersFinalizationUntilWaiterResult(t *testing.T) {
	const executionID = "exec-plan-completion"
	response := json.RawMessage(`{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Before.\n<proposed_plan>## Steps\n1. Inspect</proposed_plan>\nAfter."}]}]}`)
	m := newTUIModel(nil, nil, "test-sess")
	m.run.processing = true
	m.run.runningExecution = executionID
	m.run.currentStreamText = "Before.\n<proposed_plan>## Steps\n1. Inspect"
	m.finishTurnEvent(core.Event{Kind: core.EventTaskFinished, ExecutionID: executionID, Status: core.TaskCompleted})
	if m.run.currentStreamText == "" || m.activePlanReview != nil {
		t.Fatalf("task event finalized the plan before the authoritative waiter result: stream=%q review=%#v", m.run.currentStreamText, m.activePlanReview)
	}

	m.finishTurn(turnFinishedMsg{
		sessionID: "test-sess", executionID: executionID,
		result: core.TurnResult{
			ExecutionID: executionID, Status: core.TaskCompleted, Response: response,
		},
	})
	if m.activePlanReview == nil || len(m.entries) != 3 || m.entries[1].Kind != KindPlan || m.entries[2].Text != "After." {
		t.Fatalf("waiter result did not finalize plan ordering and review: review=%#v entries=%#v", m.activePlanReview, m.entries)
	}
}

func TestFinishTurnReportsTaskFailedWithoutModelFailure(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.run.processing = true
	m.run.runningExecution = "exec-failed"
	m.finishTurn(turnFinishedMsg{
		executionID: "exec-failed",
		result:      core.TurnResult{ExecutionID: "exec-failed", Status: core.TaskFailed},
	})

	var found bool
	for _, entry := range m.entries {
		if entry.Kind == KindSystem && entry.Text == taskFailureWithoutDetails {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected system entry reporting task failure, got entries: %+v", m.entries)
	}
	if m.run.processing {
		t.Fatal("expected running=false after task failure")
	}
}

func TestFailedTurnShowsTheProviderErrorInEitherEventOrder(t *testing.T) {
	for _, eventFirst := range []bool{true, false} {
		m := newTUIModel(nil, nil, "session")
		m.run.processing = true
		m.run.runningExecution = "failed-execution"
		event := core.Event{Kind: core.EventTaskFinished, ExecutionID: "failed-execution", Status: core.TaskFailed,
			Err: "model request failed: invalid_request (HTTP 400; invalid_function_parameters; field input[0].content[0].annotations)"}
		result := turnFinishedMsg{executionID: event.ExecutionID, result: core.TurnResult{ExecutionID: event.ExecutionID, Status: core.TaskFailed}}
		if eventFirst {
			m.finishTurnEvent(event)
			m.finishTurn(result)
		} else {
			m.finishTurn(result)
			m.finishTurnEvent(event)
		}
		if len(m.entries) != 1 || !strings.Contains(m.entries[0].Text, "invalid_function_parameters") ||
			!strings.Contains(m.entries[0].Text, "input[0].content[0].annotations") {
			t.Fatalf("eventFirst=%v, expected one entry with the model error, got %+v", eventFirst, m.entries)
		}
	}
}

func TestFailedTurnResultShowsModelFailureParameter(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	m.run.processing = true
	m.run.runningExecution = "failed-execution"
	m.finishTurn(turnFinishedMsg{
		executionID: "failed-execution",
		result: core.TurnResult{
			ExecutionID: "failed-execution", Status: core.TaskFailed,
			ModelFailure: &core.ModelFailure{
				Category: "invalid_request", StatusCode: 400, Code: "missing_required_parameter",
				Parameter: "input[0].content[0].annotations",
			},
		},
	})
	if len(m.entries) != 1 || !strings.Contains(m.entries[0].Text, "HTTP 400") ||
		!strings.Contains(m.entries[0].Text, "missing_required_parameter") ||
		!strings.Contains(m.entries[0].Text, "input[0].content[0].annotations") {
		t.Fatalf("task result omitted provider failure details: %+v", m.entries)
	}
}

func TestEscDiscardsActiveQuestion(t *testing.T) {
	m, _ := newApprovalTestModel(t)
	m.activeQuestion = &ActiveQuestion{
		Request: askuser.Request{
			ID: "req-1",
			Questions: []askuser.QuestionItem{
				{ID: "q1", Question: "Test?"},
			},
		},
	}

	mod, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEsc}))
	m = mod.(*tuiModel)

	if cmd == nil {
		t.Fatal("Esc should start discarding a pending question")
	}
	if m.activeQuestion == nil {
		t.Fatal("question should remain visible until Core confirms the discard")
	}
	mod, _ = m.Update(cmd())
	m = mod.(*tuiModel)
	if m.activeQuestion != nil || !strings.Contains(m.entries[len(m.entries)-1].Text, "No paused task") {
		t.Fatalf("Esc did not return from the question after discard settled: active=%+v entries=%+v", m.activeQuestion, m.entries)
	}
}

func TestEscDiscardsActiveToolRecovery(t *testing.T) {
	m, _ := newApprovalTestModel(t)
	m.activeToolRecovery = &ActiveToolRecovery{InvocationID: "invoke-1", ToolName: "run_command"}

	mod, cmd := m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEsc}))
	m = mod.(*tuiModel)
	if cmd == nil || m.activeToolRecovery == nil {
		t.Fatalf("Esc should request discard and preserve the card until Core confirms: cmd=%v recovery=%+v", cmd != nil, m.activeToolRecovery)
	}
	mod, _ = m.Update(cmd())
	m = mod.(*tuiModel)
	if m.activeToolRecovery != nil || !strings.Contains(m.entries[len(m.entries)-1].Text, "No paused task") {
		t.Fatalf("Esc did not close tool recovery after discard settled: recovery=%+v entries=%+v", m.activeToolRecovery, m.entries)
	}
}

func TestClearCommand(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.entries = []TranscriptEntry{
		{Kind: KindUser, Text: "User msg 1"},
		{Kind: KindAssistant, Text: "Assistant answer 1"},
	}
	// Active interactive modal should NOT be wiped by /clear
	m.activeQuestion = &ActiveQuestion{
		Request: askuser.Request{ID: "q-preserve"},
	}

	m.handleSlashCommand("/clear")

	if len(m.entries) != 0 {
		t.Errorf("expected entries to be cleared, got %d", len(m.entries))
	}
	if strings.TrimSpace(m.viewport.View()) != "" {
		t.Errorf("expected viewport to be empty, got: %q", m.viewport.View())
	}
	if m.activeQuestion == nil || m.activeQuestion.Request.ID != "q-preserve" {
		t.Errorf("expected activeQuestion modal to be preserved across /clear")
	}
}

func TestThemeSwitching(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")

	// /theme dark
	m.handleSlashCommand("/theme dark")
	if CurrentThemeMode() != "dark" {
		t.Errorf("expected dark theme mode, got: %s", CurrentThemeMode())
	}

	// /theme light
	m.handleSlashCommand("/theme light")
	if CurrentThemeMode() != "light" {
		t.Errorf("expected light theme mode, got: %s", CurrentThemeMode())
	}

	// /theme auto
	m.handleSlashCommand("/theme auto")
	if CurrentThemeMode() != "auto" {
		t.Errorf("expected auto theme mode, got: %s", CurrentThemeMode())
	}

	// /theme opens the interactive selector and Enter applies its current selection.
	m.handleSlashCommand("/theme")
	if m.modals.theme == nil || m.modals.theme.Selected != 0 {
		t.Fatalf("expected theme picker to open on current auto mode: %+v", m.modals.theme)
	}
	mod, _ := m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	m = mod.(*tuiModel)
	if m.modals.theme != nil || CurrentThemeMode() != ThemeModeAuto {
		t.Fatalf("expected Enter to apply auto theme, picker=%v mode=%q", m.modals.theme, CurrentThemeMode())
	}
}

func TestPasteMsgSafety(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	pasted := "Line 1 of multiline text\nLine 2 of multiline text\nLine 3"

	mod, _ := m.Update(tea.PasteMsg{Content: pasted})
	m = mod.(*tuiModel)

	if m.run.processing {
		t.Errorf("pasting multiline text must NOT start task execution automatically")
	}
	if m.input.composer.Value() != pasted {
		t.Errorf("expected composer to contain pasted text, got: %q", m.input.composer.Value())
	}
}

func TestActiveRecoveryModalNavigationAndEsc(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.activeRecovery = &ActiveRecovery{
		Reason:   "rate_limit (status=429, attempts=3)",
		Selected: 0,
	}

	// Render panel
	rendered := renderRecoveryPanel(m.activeRecovery, 80)
	if !strings.Contains(rendered, "Model request paused") {
		t.Errorf("expected title in recovery panel, got: %s", rendered)
	}
	if !strings.Contains(rendered, "rate_limit") {
		t.Errorf("expected reason in recovery panel, got: %s", rendered)
	}
	if !strings.Contains(rendered, "1. Retry model request") {
		t.Errorf("expected retry option in recovery panel, got: %s", rendered)
	}

	// Down arrow moves selection to discard
	mod, _ := m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown}))
	m = mod.(*tuiModel)
	if m.activeRecovery == nil || m.activeRecovery.Selected != 1 {
		t.Errorf("expected selection 1 after down arrow, got %+v", m.activeRecovery)
	}

	// Up arrow moves selection back to retry
	mod, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyUp}))
	m = mod.(*tuiModel)
	if m.activeRecovery == nil || m.activeRecovery.Selected != 0 {
		t.Errorf("expected selection 0 after up arrow, got %+v", m.activeRecovery)
	}

	// Esc requests discard but keeps the card until Core confirms it.
	mod, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEsc}))
	m = mod.(*tuiModel)
	if m.activeRecovery == nil {
		t.Fatal("expected activeRecovery to remain until Core confirmation")
	}
	lastSys := m.entries[len(m.entries)-1].Text
	if !strings.Contains(lastSys, "Paused-task management is unavailable") {
		t.Errorf("expected unavailable-runtime message, got: %s", lastSys)
	}
	mod, _ = m.Update(taskDiscardedMsg{source: discardSourceModelRecovery, discarded: true})
	m = mod.(*tuiModel)
	if m.activeRecovery != nil || !strings.Contains(m.entries[len(m.entries)-1].Text, "Model recovery discarded") {
		t.Errorf("confirmed discard did not close recovery panel: recovery=%+v entries=%+v", m.activeRecovery, m.entries)
	}
}

func TestStatusTableUsageFormatting(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.usage.contextWindow = 128000
	m.usage.estimatedInputTokens = 4200
	m.usage.totalInputTokens = 12450
	m.usage.cacheInput = 12450
	m.usage.cachedTokens = 8192
	m.usage.totalOutputTokens = 3210
	m.usage.totalTokens = 16000
	m.usage.reasoningTokens = 512

	table := m.renderStatusTable()
	if !strings.Contains(table, "Context Window: 128,000 tokens") {
		t.Errorf("expected formatted context window, got: %s", table)
	}
	if !strings.Contains(table, "est. input: 4,200") {
		t.Errorf("expected formatted estimated input, got: %s", table)
	}
	if !strings.Contains(table, "Total Tokens:   in: 12,450 (cached: 8,192)") {
		t.Errorf("expected formatted token totals, got: %s", table)
	}
	if !strings.Contains(table, "out: 3,210 (reasoning: 512)") || !strings.Contains(table, "total: 16,000") {
		t.Errorf("expected formatted output & reasoning tokens, got: %s", table)
	}
}

func TestRewindAndOpenRunningGuards(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.run.processing = true

	// /rewind while running
	m.handleSlashCommand("/rewind")
	lastSys := m.entries[len(m.entries)-1].Text
	if !strings.Contains(lastSys, "Cannot rewind while a task is running") {
		t.Errorf("expected rewind guard error, got: %s", lastSys)
	}

	// /resume while running
	m.handleSlashCommand("/resume other-sess")
	lastSys2 := m.entries[len(m.entries)-1].Text
	if !strings.Contains(lastSys2, "Cannot switch sessions while a task is running") {
		t.Errorf("expected open guard error, got: %s", lastSys2)
	}

	// /new while running
	m.handleSlashCommand("/new")
	lastSys3 := m.entries[len(m.entries)-1].Text
	if !strings.Contains(lastSys3, "Cannot start a new session while a task is running") {
		t.Errorf("expected new session guard error, got: %s", lastSys3)
	}
}

func TestQueuedTurnGeneratedToolAndCancellation(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.run.processing = true
	m.run.runningExecution = "exec-active"

	// 1. Submit turn while running -> should enter KindQueued
	m.submitTurn("Follow-up task while model works")
	if len(m.entries) == 0 {
		t.Fatalf("expected queued entry in transcript")
	}
	lastEntry := m.entries[len(m.entries)-1]
	if lastEntry.Kind != KindQueued || !strings.Contains(lastEntry.Text, "Follow-up task") {
		t.Errorf("expected KindQueued entry, got %+v", lastEntry)
	}
	rendered := renderQueuedBand(m, 80)
	if !strings.Contains(rendered, "Queued ›") || !strings.Contains(rendered, "Follow-up task") {
		t.Errorf("expected queued badge in rendered view, got: %s", rendered)
	}

	// 2. Simulate Core responding with SubmissionQueued
	mod, _ := m.Update(turnSubmittedMsg{
		sessionID: "test-sess",
		submission: core.TurnSubmission{
			Status:      core.SubmissionQueued,
			ExecutionID: "exec-queued-1",
			QueueID:     "q-1",
		},
	})
	m = mod.(*tuiModel)
	if len(m.run.queuedTurns) != 1 || m.run.queuedTurns[0].ExecutionID != "exec-queued-1" {
		t.Fatalf("expected queued turn registered in m.run.queuedTurns, got %+v", m.run.queuedTurns)
	}

	// 3. Simulate Core promoting queued turn via EventTaskStarted
	mod, _ = m.handleRuntimeEvent(core.Event{
		Kind:        core.EventTaskStarted,
		ExecutionID: "exec-queued-1",
	})
	m = mod.(*tuiModel)
	if len(m.run.queuedTurns) != 0 {
		t.Errorf("expected queued turns to be empty after task started, got %d", len(m.run.queuedTurns))
	}
	if m.run.runningExecution != "exec-queued-1" {
		t.Errorf("expected runningExecution to be exec-queued-1, got %s", m.run.runningExecution)
	}
	// Check the entry was converted to KindUser
	promoted := false
	for _, e := range m.entries {
		if e.ToolCallID == "exec-queued-1" && e.Kind == KindUser {
			promoted = true
			break
		}
	}
	if !promoted {
		t.Errorf("expected queued entry to be promoted to KindUser")
	}

	// 4. Cancellation is not reflected until Core confirms it.
	m.run.queuedTurns = append(m.run.queuedTurns, QueuedItem{ExecutionID: "exec-q2"})
	m.entries = append(m.entries, TranscriptEntry{Kind: KindQueued, ToolCallID: "exec-q2", Text: "Cancel me"})
	m.cancelQueuedTurn(false)
	if len(m.run.queuedTurns) != 1 {
		t.Fatalf("queued turn was removed before Core confirmation: %+v", m.run.queuedTurns)
	}
	m.run.cancelingQueuedExecution = "exec-q2"
	mod, _ = m.Update(queuedTurnCancelledMsg{executionID: "exec-q2"})
	m = mod.(*tuiModel)
	if len(m.run.queuedTurns) != 0 {
		t.Fatalf("confirmed queued turn was not removed: %+v", m.run.queuedTurns)
	}
	cancelledFound := false
	for _, e := range m.entries {
		if e.ToolCallID == "exec-q2" && strings.Contains(e.Text, "cancelled") {
			cancelledFound = true
			break
		}
	}
	if !cancelledFound {
		t.Errorf("expected entry to be marked as cancelled")
	}
}

func TestQueuedTurnCancellationErrorsDoNotClaimSuccess(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "exec-q1"}, {ExecutionID: "exec-q2"}}
	m.entries = []TranscriptEntry{{Kind: KindQueued, ToolCallID: "exec-q1", Text: "first"}, {Kind: KindQueued, ToolCallID: "exec-q2", Text: "latest"}}
	m.run.cancelingQueuedExecution = "exec-q2"
	mod, _ := m.Update(queuedTurnCancelledMsg{executionID: "exec-q2", err: core.ErrQueuedTurnStarted})
	m = mod.(*tuiModel)
	if len(m.run.queuedTurns) != 2 || m.entries[1].Kind != KindQueued || m.run.cancelingQueuedExecution != "" {
		t.Fatalf("failed cancellation changed queue state: queue=%+v entry=%+v pending=%q", m.run.queuedTurns, m.entries[1], m.run.cancelingQueuedExecution)
	}
	if !strings.Contains(m.entries[len(m.entries)-1].Text, "already started") {
		t.Fatalf("missing started-task feedback: %+v", m.entries)
	}

	m.run.cancelingQueuedExecution = "exec-q2"
	mod, _ = m.Update(queuedTurnCancelledMsg{executionID: "exec-q2", err: core.ErrTurnNotFound})
	m = mod.(*tuiModel)
	if len(m.run.queuedTurns) != 1 || m.entries[1].Kind != KindUser {
		t.Fatalf("missing queued item was not reconciled: queue=%+v entry=%+v", m.run.queuedTurns, m.entries[1])
	}
}

type interruptibleTUIProvider struct{ started chan struct{} }

func (*interruptibleTUIProvider) Name() string { return "host" }

func (p *interruptibleTUIProvider) CreateResponse(ctx context.Context, _ publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	select {
	case p.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *interruptibleTUIProvider) StreamResponse(ctx context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return p.CreateResponse(ctx, request, profile)
}

func TestEscKeepsQueueCancellationSeparateFromRunningTaskInterrupt(t *testing.T) {
	workspace := t.TempDir()
	projectConfig := `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"https://example.invalid","apiKey":"test-key"}},"profiles":{"primary":{"provider":"host","model":"test-model"}},"defaultProfile":"primary"},"runtime":{}}`
	if err := os.WriteFile(filepath.Join(workspace, "config.json"), []byte(projectConfig), 0600); err != nil {
		t.Fatal(err)
	}
	provider := &interruptibleTUIProvider{started: make(chan struct{}, 1)}
	client, err := core.New(core.Config{
		ProtocolAdapters: modeladapters.Adapters(),
		Workspace:        workspace, StateDir: t.TempDir(), ProjectConfig: loadTUITestProject(t, workspace), ModelProviders: map[string]publicmodel.Provider{"host": provider},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(context.Background()); err != nil {
			t.Errorf("close Core: %v", err)
		}
	})
	session, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(client, runtime, session.ID)
	input, err := core.ParseTaskInput("active task")
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(context.Background(), core.TurnRequest{Input: input}, core.StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-provider.started:
	case <-time.After(5 * time.Second):
		t.Fatal("model provider did not start")
	}
	m.run.processing = true
	m.run.runningExecution = submission.ExecutionID
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "queued-exec"}}
	m.entries = []TranscriptEntry{{Kind: KindQueued, ToolCallID: "queued-exec", Text: "waiting"}}
	mod, _ := m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEsc}))
	m = mod.(*tuiModel)
	if m.run.processing || len(m.run.queuedTurns) != 1 || m.run.cancelingQueuedExecution != "" {
		t.Fatalf("Esc did not interrupt active work independently of queued work: running=%t checkpoint=%+v queue=%+v canceling=%q", m.run.processing, m.pausedCheckpoint, m.run.queuedTurns, m.run.cancelingQueuedExecution)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := runtime.WaitTurn(ctx, submission.ExecutionID)
	if err != nil || result.Status != core.TaskCancelled {
		t.Fatalf("interrupted active turn = %#v, error=%v", result, err)
	}
}

func TestDiscardResultKeepsRecoveryOnErrorAndReportsMissingTask(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.activeRecovery = &ActiveRecovery{ExecutionID: "paused-exec"}
	m.pausedCheckpoint = &PausedCheckpoint{ExecutionID: "paused-exec"}
	m.run.discardInFlight = true
	mod, _ := m.Update(taskDiscardedMsg{source: discardSourceModelRecovery, err: errors.New("database locked")})
	m = mod.(*tuiModel)
	if m.activeRecovery == nil || m.pausedCheckpoint == nil || m.run.discardInFlight {
		t.Fatalf("failed discard lost recovery state: recovery=%+v checkpoint=%+v pending=%t", m.activeRecovery, m.pausedCheckpoint, m.run.discardInFlight)
	}
	if !strings.Contains(m.entries[len(m.entries)-1].Text, "database locked") {
		t.Fatalf("discard error not shown: %+v", m.entries)
	}

	m.run.discardInFlight = true
	mod, _ = m.Update(taskDiscardedMsg{source: discardSourceModelRecovery, discarded: false})
	m = mod.(*tuiModel)
	if m.activeRecovery != nil || m.pausedCheckpoint != nil || m.run.processing {
		t.Fatalf("missing paused task left stale recovery state: recovery=%+v checkpoint=%+v running=%t", m.activeRecovery, m.pausedCheckpoint, m.run.processing)
	}
	if !strings.Contains(m.entries[len(m.entries)-1].Text, "No paused task") {
		t.Fatalf("missing-task outcome not reported: %+v", m.entries)
	}
}

func TestLateTurnResultPreservesNextTurnStream(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.entries = []TranscriptEntry{
		{ID: "old-user", ExecutionID: "old", Kind: KindUser, Text: "first"},
		{ID: "new-user", ExecutionID: "new", Kind: KindUser, Text: "second"},
	}
	m.run.processing = true
	m.run.thinking = true
	m.run.runningExecution = "new"
	m.run.awaitingTurns["old"] = 1
	m.run.currentStreamText = "new live draft"
	m.run.currentReasoningText = "new reasoning"
	m.run.taskStartedAt = time.Now()
	m.finishTurn(turnFinishedMsg{executionID: "old", generation: 1, result: core.TurnResult{
		ExecutionID: "old", Status: core.TaskCompleted,
		Response: json.RawMessage(`{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"old canonical response"}]}]}`),
	}})
	if !m.run.processing || !m.run.thinking || m.run.runningExecution != "new" || m.run.currentStreamText != "new live draft" || m.run.currentReasoningText != "new reasoning" {
		t.Fatalf("late result changed current run: %+v", m.run)
	}
	if len(m.entries) != 3 || m.entries[1].Text != "old canonical response" || m.entries[2].ID != "new-user" || m.entries[1].TurnDuration != 0 {
		t.Fatalf("old output misplaced or borrowed duration: %+v", m.entries)
	}
}

func TestSkippedToolOrderAndReplay(t *testing.T) {
	m := newTUIModel(nil, nil, "skip")
	m.run.processing = true
	m.run.appendStreamDelta("before")
	skip := core.ToolCall{ID: "g", Name: "read_file", Skipped: true, Arguments: json.RawMessage(`{"path":"missing.txt"}`), Details: &publictool.ExecutionDetails{Output: "instruction lookup failed"}}
	send := func(kind core.EventKind, call core.ToolCall) {
		mod, _ := m.handleRuntimeEvent(core.Event{Kind: kind, Tool: call})
		m = mod.(*tuiModel)
	}
	send(core.EventToolDetails, skip)
	skip.Arguments = nil
	skip.Details = nil
	send(core.EventToolSkipped, skip)
	m.run.appendStreamDelta("retry")
	cmd := core.ToolCall{ID: "c", Name: "command", Started: true, Arguments: json.RawMessage(`{"command":"ls -la"}`)}
	send(core.EventToolDetails, cmd)
	cmd.Arguments = nil
	send(core.EventToolStarted, cmd)
	if len(m.entries) != 4 || m.entries[0].Text != "before" || m.entries[2].Text != "retry" || m.entries[3].ToolCallID != "c" {
		t.Fatalf("wrong entry order: %+v", m.entries)
	}
	history := transcriptFromHistory(json.RawMessage(`[{"type":"function_call","name":"read_file","call_id":"g","arguments":{"path":"missing.txt"}},{"type":"function_call","name":"command","call_id":"c","arguments":{}},{"type":"function_call_output","call_id":"g","status":"skipped","output":"instruction lookup failed"},{"type":"function_call_output","call_id":"unknown","status":"skipped","output":"unrelated"}]`))
	if len(history) != 2 || history[1].ToolSkipped || history[1].ToolOutput != "" {
		t.Fatalf("history=%+v", history)
	}
	for _, e := range []TranscriptEntry{m.entries[1], history[0]} {
		line := ansi.Strip(renderRoundChildEntry(e, 120))
		if e.ToolRunning || !e.ToolSkipped || !strings.Contains(line, "Skipped missing.txt · instruction lookup failed") || isCompactExploreStep(e) || summarizeToolRound([]TranscriptEntry{e}) != "Skipped 1 call" {
			t.Fatalf("entry=%+v line=%q", e, line)
		}
	}
}
