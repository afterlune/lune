package tui

import (
	"context"
	"encoding/json"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func mustPlanResponseJSON(text string) []byte {
	data, _ := json.Marshal(model.ModelResponse{
		Status: "completed",
		Output: []model.ResponseOutputItem{model.OutputMessage{
			Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "<proposed_plan>\n" + text + "\n</proposed_plan>"}},
		}},
	})
	return data
}

func TestPlanReviewIgnoresCompletedLocalQueueEntries(t *testing.T) {
	ctx := context.Background()
	client := newLazySessionTestCore(t)
	session, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close(ctx) })
	m := newTUIModel(client, runtime, session.ID)
	m.planMode = true
	m.run.processing = true
	m.run.runningExecution = "plan"
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "plan"}, {ExecutionID: "stale"}}
	m.finishTurn(turnFinishedMsg{executionID: "plan", result: core.TurnResult{
		ExecutionID: "plan", Status: core.TaskCompleted, Response: mustPlanResponseJSON("1. Fix the queue"),
	}})
	if m.taskBusy() || m.activePlanReview == nil {
		t.Fatalf("idle session still looks busy or plan review is missing: busy=%t review=%v", m.taskBusy(), m.activePlanReview)
	}
	m.cancelActivePlanReview()
	m.finishTurn(turnFinishedMsg{executionID: "plan", result: core.TurnResult{
		ExecutionID: "plan", Status: core.TaskCompleted, Response: mustPlanResponseJSON("1. Fix the queue"),
	}})
	if m.activePlanReview != nil {
		t.Fatal("completion replay reopened the dismissed review")
	}
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "stale"}}
	m.run.interruptedExecutions["finished-interrupt"] = struct{}{}
	if reason := m.slashCommandUnavailable("/plan"); reason != "" {
		t.Fatalf("slash dispatch prevented state reconciliation: %s", reason)
	}
	m.togglePlanMode()
	if m.planMode || m.taskBusy() {
		t.Fatal("stale queue prevented leaving Plan mode")
	}
}

func TestCompletedTurnCannotBeQueuedByLateAcknowledgement(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	m.run.processing = true
	m.run.awaitingTurns["done"] = 1
	m.run.submissionsInFlight = 1
	m.entries = append(m.entries, TranscriptEntry{ID: "input", Kind: KindQueued, Text: "follow-up"})
	m.finishTurn(turnFinishedMsg{executionID: "done", generation: 1, result: core.TurnResult{
		ExecutionID: "done", Status: core.TaskCompleted, Response: mustPlanResponseJSON("1. Use the result"),
	}})
	_, _ = m.Update(turnSubmittedMsg{
		entryID: "input", countedSubmission: true,
		submission: core.TurnSubmission{ExecutionID: "done", Status: core.SubmissionQueued},
	})
	m.processRuntimeEventNoRefresh(core.Event{Cursor: 3, Kind: core.EventTaskQueued, ExecutionID: "done"})
	m.processRuntimeEventNoRefresh(core.Event{Cursor: 4, Kind: core.EventTaskStarted, ExecutionID: "done"})
	if m.taskBusy() || m.entries[0].Kind != KindUser || m.activePlanReview == nil {
		t.Fatalf("late queue messages revived the turn: busy=%t entry=%s review=%v",
			m.taskBusy(), m.entries[0].Kind, m.activePlanReview)
	}
}

func TestQueueReconciliationKeepsRealFollowups(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "finish"}, {ExecutionID: "gone"}}
	m.reconcileQueue(core.RuntimeState{
		Task: core.TaskState{ExecutionID: "finish", Status: core.TaskRunning},
		Queue: []core.QueuedTurnState{
			{ExecutionID: "finish", Status: "active"},
			{ExecutionID: "next", QueueID: "queue-next", Status: "queued"},
		},
	}, "finish")
	if !m.taskBusy() || len(m.run.queuedTurns) != 1 || m.run.queuedTurns[0].QueueID != "queue-next" {
		t.Fatalf("authoritative follow-up was lost: %+v", m.run.queuedTurns)
	}
}

func TestPausedSubmissionRestoresUnsentText(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	m.run.processing = true
	m.run.submissionsInFlight = 1
	m.entries = append(m.entries, TranscriptEntry{ID: "unsent", Kind: KindUser, Text: "keep this draft"})
	m.Update(turnSubmittedMsg{entryID: "unsent", countedSubmission: true, err: core.ErrTaskPaused})
	if m.run.processing || m.input.composer.Value() != "keep this draft" || countEntriesContaining(m, "keep this draft") != 0 {
		t.Fatalf("rejected submission left on transcript or lost draft: %v %q", m.entries, m.input.composer.Value())
	}
}
