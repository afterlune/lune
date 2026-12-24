package core

import (
	"context"
	"encoding/json"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"testing"
)

func TestCapPermissionMode(t *testing.T) {
	if got, err := (&Core{}).capPermissionMode(PermissionFullAccess, PermissionWorkspace); err != nil || got != PermissionWorkspace {
		t.Fatalf("full-access capped at workspace = %q", got)
	}
	if got, err := (&Core{}).capPermissionMode(PermissionReadOnly, PermissionWorkspace); err != nil || got != PermissionReadOnly {
		t.Fatalf("read-only capped at workspace = %q", got)
	}
	if got, err := (&Core{}).capPermissionMode(PermissionMode("invalid"), PermissionWorkspace); err == nil {
		t.Fatalf("invalid checkpoint permission capped at workspace = %q", got)
	}
	if got, err := (&Core{}).capPermissionMode(PermissionMode("auto"), PermissionWorkspace); err == nil {
		t.Fatalf("retired auto mode capped at workspace = %q", got)
	}
}

func TestTurnPermissionLimitPersistsAlongsideCappedMode(t *testing.T) {
	provider := &barrierHostProvider{entered: make(chan string, 1), release: make(chan struct{}, 1)}
	client := newProgrammaticCore(t, provider)
	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "limited"),
		PermissionMode: PermissionFullAccess, PermissionLimit: PermissionWorkspace,
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	_ = receiveProviderInput(t, provider.entered)
	row, found, err := client.queue.store.QueuedTurnByExecutionID(context.Background(), saved.ID, submission.ExecutionID)
	if err != nil || !found {
		t.Fatal(err)
	}
	var stored storedTurnRequest
	if err := json.Unmarshal(row.Request, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.PermissionOverride != string(PermissionWorkspace) || stored.PermissionLimit != string(PermissionWorkspace) {
		provider.release <- struct{}{}
		_, _ = runtime.WaitTurn(context.Background(), submission.ExecutionID)
		t.Fatalf("stored mode=%q limit=%q; want both workspace", stored.PermissionOverride, stored.PermissionLimit)
	}
	provider.release <- struct{}{}
	if _, err := runtime.WaitTurn(context.Background(), submission.ExecutionID); err != nil {
		t.Fatal(err)
	}
}

func TestExplicitTurnPermissionsArePinnedWithoutChangingCore(t *testing.T) {
	for _, mode := range []PermissionMode{PermissionReadOnly, PermissionWorkspace, PermissionFullAccess} {
		t.Run(string(mode), func(t *testing.T) {
			provider := &barrierHostProvider{entered: make(chan string, 2), release: make(chan struct{}, 2)}
			client := newProgrammaticCore(t, provider)
			saved, err := client.CreateSession(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			first, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "first"), PermissionMode: mode}, StartIfIdle)
			if err != nil {
				t.Fatal(err)
			}
			_ = receiveProviderInput(t, provider.entered)
			second, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "queued"), PermissionMode: mode}, QueueInput)
			if err != nil {
				t.Fatal(err)
			}
			if err = client.SetPermissionMode(PermissionFullAccess); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{first.ExecutionID, second.ExecutionID} {
				row, found, err := client.queue.store.QueuedTurnByExecutionID(context.Background(), saved.ID, id)
				if err != nil || !found {
					t.Fatalf("queue found=%v err=%v", found, err)
				}
				var stored storedTurnRequest
				if err = json.Unmarshal(row.Request, &stored); err != nil {
					t.Fatal(err)
				}
				if stored.PermissionOverride != string(mode) {
					t.Fatalf("permission=%q want=%q", stored.PermissionOverride, mode)
				}
			}
			provider.release <- struct{}{}
			_ = receiveProviderInput(t, provider.entered)
			provider.release <- struct{}{}
			if _, err = runtime.WaitTurn(context.Background(), second.ExecutionID); err != nil {
				t.Fatal(err)
			}
			if client.PermissionMode() != PermissionFullAccess {
				t.Fatal("turn mutated Core mode")
			}
		})
	}
}

func TestExtensionTurnsPreserveExplicitPermissions(t *testing.T) {
	for _, mode := range []PermissionMode{"", PermissionReadOnly, PermissionWorkspace, PermissionFullAccess} {
		t.Run(string(mode), func(t *testing.T) {
			provider := &barrierHostProvider{entered: make(chan string, 1), release: make(chan struct{}, 1)}
			client := newProgrammaticCore(t, provider)
			saved, err := client.CreateSession(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "extension"), Extensions: map[string]json.RawMessage{"custom": json.RawMessage(`{"active":true}`)}, PermissionMode: mode}, StartIfIdle)
			if err != nil {
				t.Fatal(err)
			}
			_ = receiveProviderInput(t, provider.entered)
			row, found, err := client.queue.store.QueuedTurnByExecutionID(context.Background(), saved.ID, submission.ExecutionID)
			if err != nil || !found {
				t.Fatal(err)
			}
			var stored storedTurnRequest
			if err = json.Unmarshal(row.Request, &stored); err != nil {
				t.Fatal(err)
			}
			wantMode := mode
			if wantMode == "" {
				wantMode = client.PermissionMode()
			}
			if stored.PermissionOverride != string(wantMode) || string(stored.Extensions["custom"]) != `{"active":true}` {
				provider.release <- struct{}{}
				_, _ = runtime.WaitTurn(context.Background(), submission.ExecutionID)
				t.Fatalf("permission=%q extensions=%#v; want %q and opaque state", stored.PermissionOverride, stored.Extensions, wantMode)
			}
			provider.release <- struct{}{}
			if _, err = runtime.WaitTurn(context.Background(), submission.ExecutionID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWaitTurnWhileResultReplacesQueueEntry(t *testing.T) {
	responses := make([]*publicmodel.ModelResponse, 32)
	for i := range responses {
		responses[i] = hostTextResponse("done")
	}
	client := newProgrammaticCore(t, &scriptedHostProvider{responses: responses})
	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	for range responses {
		submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "complete immediately"), PermissionMode: PermissionWorkspace}, QueueInput)
		if err != nil {
			t.Fatal(err)
		}
		result, err := runtime.WaitTurn(context.Background(), submission.ExecutionID)
		if err != nil || result.Status != TaskCompleted {
			t.Fatalf("completion=%+v err=%v", result, err)
		}
	}
}

func TestInvalidExplicitPermissionIsRejectedBeforeAdmission(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{})
	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "invalid"), PermissionMode: "invalid"}, StartIfIdle); err == nil {
		t.Fatal("accepted invalid permission")
	}
	state, err := runtime.State(context.Background())
	if err != nil || len(state.Queue) > 0 {
		t.Fatalf("invalid admission changed queue: %+v err=%v", state, err)
	}
}
