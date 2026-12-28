package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestSessionTitleArchiveForkAndLatest(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	ctx := context.Background()

	history := json.RawMessage(`[{"type":"message","role":"user","content":"review this"}]`)
	source, err := client.CreateSession(ctx, history)
	if err != nil {
		t.Fatal(err)
	}
	settings := SessionSettings{ModelProfile: "review", ReasoningEffort: publicmodel.ReasoningEffortHigh}
	if err := client.SetSessionSettings(ctx, source.ID, settings); err != nil {
		t.Fatal(err)
	}
	if err := client.SetSessionTitle(ctx, source.ID, "  Review thread  "); err != nil {
		t.Fatal(err)
	}
	if err := client.SetSessionArchived(ctx, source.ID, true); err != nil {
		t.Fatal(err)
	}
	active, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	latest, found, err := client.LatestSession(ctx)
	if err != nil || !found || latest.ID != active.ID {
		t.Fatalf("LatestSession = %#v, found=%v, error=%v", latest, found, err)
	}
	ordinary, err := client.ListSessions(ctx, 30, false)
	if err != nil || len(ordinary) != 1 || ordinary[0].ID != active.ID {
		t.Fatalf("active sessions = %#v, error=%v", ordinary, err)
	}
	all, err := client.ListSessions(ctx, 30, true)
	if err != nil || len(all) != 2 {
		t.Fatalf("all sessions = %#v, error=%v", all, err)
	}
	archived, err := client.GetSession(ctx, source.ID)
	if err != nil || archived.Title != "Review thread" || !archived.Archived {
		t.Fatalf("archived session = %#v, error=%v", archived, err)
	}

	fork, err := client.ForkSession(ctx, source.ID)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if fork.ID == source.ID || string(fork.History) != string(history) || !reflect.DeepEqual(fork.Settings, settings) || fork.Title != "" || fork.Archived {
		t.Fatalf("fork = %#v", fork)
	}
	if err := client.SetSessionTitle(ctx, fork.ID, " "); err != nil {
		t.Fatalf("clear title: %v", err)
	}
	if err := client.SetSessionTitle(ctx, fork.ID, strings.Repeat("界", 121)); err == nil {
		t.Fatal("title longer than 120 characters should be rejected")
	}
	cleared, err := client.GetSession(ctx, fork.ID)
	if err != nil || cleared.Title != "" {
		t.Fatalf("cleared title = %q, error=%v", cleared.Title, err)
	}
}

func TestOfflinePayloadUpgradeAndFutureVersionRejection(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	ctx := context.Background()

	created, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil || created.DataVersion != CurrentSessionDataVersion || !created.AgentUsageComplete {
		t.Fatalf("new session data_version = %d, error=%v", created.DataVersion, err)
	}

	for _, dataVersion := range []int{-1, 0, 1, 5, 6, CurrentSessionDataVersion + 1} {
		id := "version-" + strconv.Itoa(dataVersion)
		data, _ := json.Marshal(map[string]any{"data_version": dataVersion, "history": json.RawMessage("null")})
		if err := client.sessions.Create(ctx, storage.Snapshot{ID: id, Workspace: workspace, Data: data}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.GetSession(ctx, id); err == nil || !strings.Contains(err.Error(), "unsupported data version") {
			t.Fatalf("GetSession(%d) error = %v, want unsupported data version", dataVersion, err)
		}
	}
}

func TestResumeRejectsCheckpointWithoutTaskSettingsSnapshot(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runID := client.checkpoints.CheckpointID(saved.ID)
	if err := client.checkpoints.Create(context.Background(), agentloop.Checkpoint{StepResult: agentloop.StepResult{State: agentloop.State{RunID: runID, ExecutionID: "test-execution"}}}); err != nil {
		t.Fatalf("create old checkpoint: %v", err)
	}

	if _, err := client.ResumeTask(context.Background(), saved.ID); err == nil || !strings.Contains(err.Error(), "task settings version 0") {
		t.Fatalf("ResumeTask error = %v, want unsupported settings checkpoint error", err)
	}
	if state := client.ActiveTasks(); len(state) != 0 {
		t.Fatalf("task state after rejected resume = %#v, want idle", state)
	}
	if pending, err := client.hasPending(context.Background(), saved.ID); err != nil || !pending {
		t.Fatalf("checkpoint after rejected resume: pending=%v err=%v; want preserved", pending, err)
	}
	state, found, err := client.checkpoints.PendingStateFor(context.Background(), saved.ID)
	if err != nil || !found || state.TaskSettingsVersion != 0 {
		t.Fatalf("old checkpoint after rejection: found=%v state=%#v err=%v", found, state, err)
	}
}

func TestCoreLeavesLegacyCheckpointFileUntouched(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	path := filepath.Join(stateDir, "checkpoints.db")
	const want = "legacy checkpoint"
	if err := os.WriteFile(path, []byte(want), 0600); err != nil {
		t.Fatal(err)
	}
	client := openSettingsCore(t, workspace, stateDir)
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("legacy checkpoint changed: %q, error=%v", got, err)
	}
}

func TestRewindSessionPreservesWholeTurnsAndRejectsPausedTasks(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	ctx := context.Background()
	history := json.RawMessage(`[
		{"type":"message","role":"user","content":"one"},
		{"type":"message","role":"assistant","content":"answer one"},
		{"type":"message","role":"user","content":"two"},
		{"type":"function_call","call_id":"call-1","name":"read_file","arguments":"{}"},
		{"type":"function_call_output","call_id":"call-1","output":"result"},
		{"type":"message","role":"assistant","content":"answer two"},
		{"type":"message","role":"user","content":"three"},
		{"type":"message","role":"assistant","content":"answer three"}
	]`)
	saved, err := client.CreateSession(ctx, history)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := client.RewindSession(ctx, saved.ID, 1)
	if err != nil || removed != 1 {
		t.Fatalf("RewindSession removed=%d, error=%v", removed, err)
	}
	updated, err := client.GetSession(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	var items []map[string]any
	if err := json.Unmarshal(updated.History, &items); err != nil {
		t.Fatalf("decode rewound history %s: %v", updated.History, err)
	}
	if len(items) != 6 || items[3]["type"] != "function_call" || items[4]["type"] != "function_call_output" {
		t.Fatalf("rewound history split a user turn or tool pair: %s", updated.History)
	}
	removed, err = client.RewindSession(ctx, saved.ID, 10)
	if err != nil || removed != 2 {
		t.Fatalf("oversized rewind removed=%d, error=%v; want all two remaining turns", removed, err)
	}
	updated, err = client.GetSession(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(updated.History)) != "[]" {
		t.Fatalf("rewind to start left history %s", updated.History)
	}
	if _, err := client.RewindSession(ctx, saved.ID, 0); err == nil {
		t.Fatal("zero rewind should be rejected")
	}

	checkpointID := client.checkpoints.CheckpointID(saved.ID)
	createBareTestCheckpoint(t, client, checkpointID)
	if _, err := client.RewindSession(ctx, saved.ID, 1); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("rewind with pending task error = %v", err)
	}
}

func TestDeleteSessionDeletesItsCheckpoint(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	workspace, stateDir := t.TempDir(), t.TempDir()
	writeSettingsConfig(t, workspace, server.URL)
	client := openSettingsCore(t, workspace, stateDir)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	parentID := client.checkpoints.CheckpointID(saved.ID)
	createBareTestCheckpoint(t, client, parentID)
	client.mu.Lock()
	client.tasks.start(TaskState{SessionID: saved.ID, TaskID: "busy-task", Status: TaskRunning}, nil)
	client.mu.Unlock()
	if err := client.DeleteSession(context.Background(), saved.ID); err == nil {
		t.Fatal("DeleteSession deleted a currently running session")
	}
	client.mu.Lock()
	client.tasks.end(saved.ID, "busy-task")
	client.mu.Unlock()

	if err := client.DeleteSession(context.Background(), saved.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := client.GetSession(context.Background(), saved.ID); err == nil {
		t.Fatal("deleted session still exists")
	}
	if _, err := client.checkpoints.Load(context.Background(), parentID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("checkpoint %q after delete: %v", parentID, err)
	}
	if err := client.DeleteSession(context.Background(), saved.ID); err == nil {
		t.Fatal("repeat DeleteSession should report the missing session")
	}
}

func createBareTestCheckpoint(t *testing.T, client *Core, runID string) {
	t.Helper()
	if err := client.checkpoints.Create(context.Background(), agentloop.Checkpoint{StepResult: agentloop.StepResult{State: agentloop.State{RunID: runID, ExecutionID: "test-execution"}}}); err != nil {
		t.Fatalf("create checkpoint %q: %v", runID, err)
	}
}

func TestRewindNextRequestUsesOnlyRetainedTurns(t *testing.T) {
	ctx := context.Background()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("kept answer"), hostTextResponse("obsolete answer"), hostTextResponse("updated")}}
	client := newProgrammaticCore(t, provider)
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	submit := func(text string) {
		t.Helper()
		if _, err := client.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: mustSettingsTaskInput(t, text)}); err != nil {
			t.Fatal(err)
		}
	}
	submit("kept prompt")
	submit("obsolete prompt")
	if n, err := client.RewindSession(ctx, saved.ID, 1); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	submit("edited prompt")
	if len(provider.seenRequests) != 3 {
		t.Fatal(len(provider.seenRequests))
	}
	input, err := json.Marshal(provider.seenRequests[2].Input)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(input), "obsolete") || !strings.Contains(string(input), "kept answer") || !strings.Contains(string(input), "edited prompt") {
		t.Fatalf("rewound input %s", input)
	}
}

func TestReleasingOldTaskPreservesNewAttemptAndParent(t *testing.T) {
	var c Core
	parent := TaskState{SessionID: "parent", TaskID: "p", ExecutionID: "p", Status: TaskRunning}
	child := TaskState{SessionID: "child", TaskID: "first", ExecutionID: "c", QueueID: "q", Status: TaskRunning}
	c.tasks.start(parent, nil)
	c.tasks.start(child, nil)
	hub := c.eventHub("child")
	c.tasks.end("child", "first")
	if !c.IsSessionRunning("child") {
		t.Fatal("claim disappeared before commit")
	}
	c.releaseClaim("child", "first")
	child.TaskID = "resumed"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.tasks.start(child, cancel)
	hub.publishLive(Event{ExecutionID: "c", TaskID: "resumed", Stream: &ModelStreamEvent{RequestID: "r", Delta: "new"}})
	c.tasks.end("child", "first")
	c.releaseClaim("child", "first")
	if draft := hub.answer(child); draft == nil || draft.Text != "new" {
		t.Fatal("lost resumed answer preview")
	}
	if active := c.ActiveTasks(); len(active) != 2 || active[0].TaskID != "resumed" || active[1].TaskID != "p" {
		t.Fatal(active)
	}
	if stop, ok := c.tasks.interruptRunning("child", "c"); !ok || stop == nil {
		t.Fatal("lost cancellation handle")
	} else {
		stop()
	}
	if ctx.Err() == nil {
		t.Fatal("wrong cancellation handle")
	}
	c.tasks.end("child", "resumed")
	c.releaseClaim("child", "resumed")
	if hub.answer(child) != nil {
		t.Fatal("answer retained after commit")
	}
	if active := c.ActiveTasks(); len(active) != 1 || active[0].TaskID != "p" {
		t.Fatal(active)
	}
	c.tasks.end("parent", "p")
	if len(c.ActiveTasks()) != 0 {
		t.Fatal("manual task retained")
	}
}
