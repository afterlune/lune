package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestSessionRuntimeEventLogStoresSafeProjectionAndReplays(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("unused")}})
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	events, err := runtime.SubscribeEvents(ctx, 0)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		for range events {
		}
	})
	client.emit(Event{Kind: EventToolStarted, SessionID: saved.ID, Err: "private error",
		Tool:         ToolCall{Name: "write_file", Arguments: json.RawMessage(`{"content":"private secret"}`)},
		Approval:     &ApprovalRequest{ID: "approval", Tool: "write_file", Arguments: json.RawMessage(`{"path":"private approval"}`)},
		ToolRecovery: &ToolRecoveryRequest{InvocationID: "invocation", Arguments: json.RawMessage(`{"token":"private recovery"}`)},
		Compaction:   &ContextCompactionDetails{Stage: "failed", Err: "private compaction error"},
	})
	client.emit(Event{Kind: EventModelStream, SessionID: saved.ID, Stream: &ModelStreamEvent{Type: "text_delta", Delta: "live-only secret"}})
	var durable Event
	var live Event
	deadline := time.After(time.Second)
	for durable.Kind == "" || live.Kind == "" {
		select {
		case event := <-events:
			if event.Kind == EventToolStarted {
				durable = event
			}
			if event.Kind == EventModelStream {
				live = event
			}
		case <-deadline:
			t.Fatal("runtime events were not delivered")
		}
	}
	if durable.Cursor == 0 || string(durable.Tool.Arguments) != "null" || durable.Err != "" || durable.Approval == nil || string(durable.Approval.Arguments) != "null" || durable.ToolRecovery == nil || string(durable.ToolRecovery.Arguments) != "null" || durable.Compaction == nil || durable.Compaction.Err != "" {
		t.Fatalf("durable projection = %#v", durable)
	}
	if live.Cursor != 0 || live.Stream == nil || live.Stream.Delta != "live-only secret" {
		t.Fatalf("live event = %#v", live)
	}
	stored, err := client.events.RuntimeEventsAfter(context.Background(), saved.ID, 0, 10)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored events = %#v, error=%v", stored, err)
	}
	for _, private := range []string{"private secret", "private error", "private approval", "private recovery", "private compaction error", "live-only secret"} {
		if strings.Contains(string(stored[0].Payload), private) {
			t.Fatalf("unsafe event payload persisted: %s", stored[0].Payload)
		}
	}
	// A new subscriber replays the durable event by cursor, while model deltas stay transient.
	replayCtx, cancelReplay := context.WithCancel(context.Background())
	replay, err := runtime.SubscribeEvents(replayCtx, 0)
	if err != nil {
		cancelReplay()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancelReplay()
		for range replay {
		}
	})
	select {
	case event := <-replay:
		if event.Cursor != durable.Cursor || event.Kind != EventToolStarted {
			t.Fatalf("replayed event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("durable event replay was not delivered")
	}
}

func TestRuntimeEventsSurviveRewindButForksStartWithoutRuntimeState(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("unused")}})
	history := json.RawMessage(`[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]`)
	saved, err := client.CreateSession(context.Background(), history)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	client.emit(Event{Kind: EventTaskStarted, SessionID: saved.ID, ExecutionID: "event-only", Status: TaskRunning})
	if removed, err := client.RewindSession(context.Background(), saved.ID, 1); err != nil || removed != 1 {
		t.Fatalf("RewindSession = %d, error=%v", removed, err)
	}
	oldEvents, err := client.events.RuntimeEventsAfter(context.Background(), saved.ID, 0, 10)
	if err != nil || len(oldEvents) != 1 {
		t.Fatalf("events after rewind = %#v, error=%v", oldEvents, err)
	}
	sub, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "queued original work")}, QueueInput)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := client.ForkSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := client.queue.store.QueuedTurns(context.Background(), fork.ID)
	if err != nil || len(queued) != 0 {
		t.Fatalf("fork queue = %#v, error=%v", queued, err)
	}
	cursor, err := client.events.LatestRuntimeEventCursor(context.Background(), fork.ID)
	if err != nil || cursor != 0 {
		t.Fatalf("fork event cursor = %d, error=%v", cursor, err)
	}
	_, _ = runtime.WaitTurn(context.Background(), sub.ExecutionID)
}

func TestRecentRuntimeEventsBySession(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var store storage.SessionStore
			if backend == "sqlite" {
				db, err := sql.Open("sqlite", ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				db.SetMaxOpenConns(1)
				store, err = session.OpenWithDB(db)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				store = memory.NewSessionStore()
			}
			defer store.Close()
			rt := &SessionRuntime{core: &Core{events: store}, sessionID: "a"}
			if empty, err := rt.RecentRuntimeEvents(ctx, 200); err != nil || len(empty) != 0 {
				t.Fatal("empty history", err)
			}
			for _, limit := range []int{-1, 0, 2001} {
				if _, err := rt.RecentRuntimeEvents(ctx, limit); err == nil {
					t.Fatalf("accepted limit %d", limit)
				}
			}
			var cursors []int64
			for range 2001 {
				cursor, err := store.AppendRuntimeEvent(ctx, "a", json.RawMessage(`{"sessionId":"a","kind":"tool_finished"}`))
				if err != nil {
					t.Fatal(err)
				}
				cursors = append(cursors, cursor)
				if _, err := store.AppendRuntimeEvent(ctx, "b", json.RawMessage(`{"sessionId":"b","kind":"usage"}`)); err != nil {
					t.Fatal(err)
				}
			}
			recent, err := store.RecentRuntimeEvents(ctx, "a", 1)
			if err != nil || len(recent) != 1 || len(recent[0].Payload) == 0 {
				t.Fatal("missing latest event", err)
			}
			recent[0].Payload[0] = '!' // Returned data must not alias the store.
			for _, limit := range []int{1, 200, 1001, 2000} {
				events, err := rt.RecentRuntimeEvents(ctx, limit)
				if err != nil || len(events) != limit {
					t.Errorf("requested %d recent events, got %d: %v", limit, len(events), err)
					continue
				}
				for i, event := range events {
					if event.Cursor != cursors[len(cursors)-limit+i] || event.SessionID != "a" || event.Kind != EventToolFinished || event.OccurredAt.IsZero() {
						t.Fatalf("wrong event at %d of %d: session=%s cursor=%d", i, limit, event.SessionID, event.Cursor)
					}
				}
			}
		})
	}
}

func TestCommandOutcomeSurvivesEventProjection(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{})
	ctx := t.Context()
	saved, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntimeReadOnly(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	exit := 7
	for _, tc := range []struct {
		status CommandStatus
		code   *int
		failed bool
	}{
		{CommandFailed, &exit, true}, {CommandInterrupted, nil, true}, {CommandCancelled, nil, true}, {CommandTimedOut, nil, true}, {CommandSucceeded, nil, false}, {CommandRunning, nil, false},
	} {
		details := publictool.ExecutionDetails{Command: &publictool.CommandOutput{Command: publictool.CommandInfo{Status: tc.status, ExitCode: tc.code}, Output: "private"}}
		client.onToolEvent(tool.ToolEvent{Context: ctx, ExecutionID: "step", SessionID: saved.ID, Name: "command", AgentID: "child", Details: &details})
		events, err := rt.RecentRuntimeEvents(ctx, 1)
		if err != nil || len(events) != 1 {
			t.Fatal("missing event", err)
		}
		ev := events[0]
		if ev.AgentID != "child" || ev.CommandStatus != tc.status || ev.ToolFailed() != tc.failed || ev.Tool.Details != nil || (tc.code != nil && (ev.CommandExitCode == nil || *ev.CommandExitCode != exit)) {
			t.Fatal("incorrect command projection", tc.status)
		}
	}
}

func TestRecoveredCommandRetainsExitEvidence(t *testing.T) {
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	ctx := t.Context()
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntimeReadOnly(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	exit := 17
	for _, kind := range []string{publicmodel.OutcomeFailure, publicmodel.OutcomeCancelled, publicmodel.OutcomeSkipped, publicmodel.OutcomeResolved} {
		row := storage.ToolInvocation{SessionID: saved.ID, RunID: c.checkpoints.CheckpointID(saved.ID), ExecutionID: "exec", Name: "command", CallID: "call", InvocationID: kind, Arguments: []byte("{}")}
		if _, created, err := c.invocations.StartToolInvocation(ctx, row); err != nil || !created {
			t.Fatal(err)
		}
		if kind == publicmodel.OutcomeSkipped || kind == publicmodel.OutcomeResolved {
			if err := c.invocations.MarkToolInvocationUnknown(ctx, row.RunID, kind); err != nil {
				t.Fatal(err)
			}
			choice := ToolRecoveryResolution{Decision: ToolRecoverySkip}
			if kind == publicmodel.OutcomeResolved {
				choice = ToolRecoveryResolution{Decision: ToolRecoveryResolve, Output: `{"command":{"status":"failed","exit_code":17}}`}
			}
			if err := c.resolveToolRecovery(ctx, saved.ID, kind, choice); err != nil {
				t.Fatal(err)
			}
		} else {
			outcome := publicmodel.ToolOutcome{Kind: kind}
			if kind == publicmodel.OutcomeFailure {
				outcome.CommandStatus = "failed"
				outcome.ExitCode = &exit
			} else {
				row.Name = "edit_file"
			}
			out := publicmodel.InputFunctionCallOutput{CallID: row.CallID, Outcome: outcome, Output: publicmodel.NewToolOutputText("clipped")}
			if err := c.commitToolResult(ctx, row, out, nil, nil, finishEvent(ctx, row, outcome, true)); err != nil {
				t.Fatal(err)
			}
		}
		got, err := c.invocations.GetToolInvocationForSession(ctx, saved.ID, kind)
		if err != nil {
			t.Fatal(err)
		}
		live, unsub := c.eventHub(saved.ID).subscribeLive()
		defer unsub()
		before, _ := rt.LatestRuntimeEventCursor(ctx)
		for range 2 {
			out, err := c.replayToolCall(ctx, got)
			if err != nil || out.Outcome.Kind != kind {
				t.Fatal(err, out.Outcome.Kind)
			}
		}
		select {
		case e := <-live:
			t.Fatalf("replay republished %s", e.Kind)
		default:
		}
		after, _ := rt.LatestRuntimeEventCursor(ctx)
		if before != after {
			t.Fatal("replay duplicated completion")
		}
		events, err := rt.RecentRuntimeEvents(ctx, 1)
		if err != nil || len(events) != 1 {
			t.Fatal(err)
		}
		e := events[0]
		if !e.Tool.Recovered || e.Tool.Details != nil || e.Tool.Outcome != kind || e.Tool.Skipped != (kind == publicmodel.OutcomeSkipped) || e.ToolFailed() != (kind == publicmodel.OutcomeFailure || kind == publicmodel.OutcomeCancelled) {
			t.Fatal(e.Tool)
		}
		if kind == publicmodel.OutcomeFailure {
			if e.CommandExitCode == nil || *e.CommandExitCode != 17 {
				t.Fatal("lost exit")
			}
		} else if e.CommandExitCode != nil || e.CommandStatus != "" {
			t.Fatal("fabricated exit")
		}
	}
}

type failedRead struct{ *countedHostTool }

func (r failedRead) Run(context.Context, json.RawMessage) publictool.Result {
	return publictool.Result{Err: sql.ErrNoRows}
}

func TestFailedToolProjectionAfterReceiptCleanup(t *testing.T) {
	ctx := t.Context()
	read := failedRead{&countedHostTool{name: "fixture_read", permissionClass: publictool.PermissionWorkspaceRead}}
	reg := read.registration()
	reg.Tool = read
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostToolCallResponse("call", read.name, "{}"), hostTextResponse("done")}}
	c := newProgrammaticCore(t, provider, reg)
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: mustSettingsTaskInput(t, "inspect")})
	if err != nil || result.Status != TaskCompleted {
		t.Fatal("turn", err, result.Status)
	}
	rt, err := c.OpenSessionRuntimeReadOnly(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	view, err := rt.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, entry := range view.Entries {
		if entry.CallEntryID != "" {
			if !entry.Outcome.Failed() || entry.Outcome.Kind != publicmodel.OutcomeFailure || entry.InvocationID == "" {
				t.Fatal("missing failed result in timeline")
			}
			id = entry.InvocationID
		}
	}
	if id == "" {
		t.Fatal("missing output")
	}
	events, err := rt.RecentRuntimeEvents(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range events {
		if e.Kind == EventToolFinished && e.Tool.InvocationID == id {
			count++
			if !e.ToolFailed() || e.Tool.Outcome != publicmodel.OutcomeFailure {
				t.Fatal("event disagrees with transcript")
			}
		}
	}
	if count != 1 {
		t.Fatal("completion count", count)
	}
	wire, err := json.Marshal(provider.seenRequests[1])
	if err != nil || strings.Contains(string(wire), `"outcome":`) {
		t.Fatal("host outcome leaked into request", err)
	}
}
