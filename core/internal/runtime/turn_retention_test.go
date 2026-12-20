package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
)

func TestInterruptedInputsSurviveEditReplayAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	provider := &barrierHostProvider{entered: make(chan string, 2), release: make(chan struct{}, 2)}
	c, _, cfg := newFaultyRuntime(t, provider)
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	submit := func(text string, mode SubmissionMode) TurnSubmission {
		sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, text)}, mode)
		if err != nil {
			t.Fatal(err)
		}
		return sub
	}
	first := submit("[Runtime context]\noriginal request", StartIfIdle)
	receiveProviderInput(t, provider.entered)
	if err := c.SetSessionHistory(ctx, saved.ID, json.RawMessage("[]")); err == nil {
		t.Fatal("overwrote active turn")
	}
	child := submit("obsolete input", SteerInput)
	stale, err := c.loadSteeringInputs(ctx, saved.ID, first.ExecutionID, false)
	if err != nil || len(stale) != 1 {
		t.Fatalf("load: %v %v", stale, err)
	}
	if _, _, err := rt.ReplaceQueuedTurnInput(ctx, child.ExecutionID, mustSettingsTaskInput(t, "keep my data")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		accepted, err := c.acknowledgeSteeringInputs(ctx, saved.ID, first.ExecutionID, stale)
		if err != nil || len(accepted) != 1 {
			t.Fatalf("ack: %v %v", accepted, err)
		}
		raw, _ := json.Marshal(accepted)
		if !strings.Contains(string(raw), "keep my data") {
			t.Fatalf("stale input: %s", raw)
		}
	}
	withdrawn := submit("withdrawn input", QueueInput)
	if err := rt.CancelQueuedTurn(ctx, withdrawn.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if ok, err := rt.Interrupt(ctx, first.ExecutionID); !ok || err != nil {
		t.Fatalf("interrupt: %v %v", ok, err)
	}
	if result, err := rt.WaitTurn(ctx, first.ExecutionID); err != nil || result.Status != TaskCancelled {
		t.Fatalf("result: %v %v", result, err)
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	c, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	rt, err = c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	next := submit("follow up", StartIfIdle)
	receiveProviderInput(t, provider.entered)
	provider.release <- struct{}{}
	if result, err := rt.WaitTurn(ctx, next.ExecutionID); err != nil || result.Status != TaskCompleted {
		t.Fatalf("next: %v %v", result, err)
	}
	after, err := c.getSession(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !hasSessionHistory(after.History) {
		t.Fatal("empty transcript")
	}
	for _, raw := range []json.RawMessage{after.History, after.ModelContext} {
		if !hasSessionHistory(raw) {
			continue
		}
		history := string(raw)
		if strings.Count(history, "original request") != 1 || strings.Count(history, "keep my data") != 1 || strings.Contains(history, "obsolete input") || strings.Contains(history, "withdrawn input") || strings.Index(history, "original request") > strings.Index(history, "keep my data") {
			t.Fatalf("wrong conversation: %s", history)
		}
	}
}

type failedControl struct{ storage.ControlChannel }

func (failedControl) PublishControl(context.Context, storage.ControlSignal) error {
	return errors.New("publish failed")
}

func TestInterruptPublishFailureIsReported(t *testing.T) {
	ctx := context.Background()
	provider := &barrierHostProvider{entered: make(chan string, 1), release: make(chan struct{}, 1)}
	c := newProgrammaticCore(t, provider)
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "remote")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	receiveProviderInput(t, provider.entered)
	remote := &Core{sessions: c.sessions, controlChannel: failedControl{}}
	if ok, err := remote.interruptExecution(ctx, saved.ID, sub.ExecutionID); ok || err == nil {
		t.Fatalf("remote interrupt: %t %v", ok, err)
	}
	provider.release <- struct{}{}
	if result, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || result.Status != TaskCompleted {
		t.Fatalf("local task: %v %v", result, err)
	}
}

func TestDiscardFailureLeavesCheckpointRecoverable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, faults, _ := newFaultyRuntime(t, &scriptedHostProvider{responses: []*publicmodel.ModelResponse{askUserToolCallResponse("choose", []string{"yes"})}}, pauseToolRegistration())
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "paused input")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || result.Status != TaskPaused {
		t.Fatalf("pause: %v %v", result, err)
	}
	if err := c.SetSessionHistory(ctx, saved.ID, json.RawMessage("[]")); err == nil {
		t.Fatal("overwrote paused turn")
	}
	faults.discardFailures.Store(1)
	if ok, err := rt.DiscardPaused(ctx); ok || err == nil {
		t.Fatalf("failed discard: %v %v", ok, err)
	}
	if _, found, err := c.pendingState(ctx, saved.ID); err != nil || !found {
		t.Fatalf("checkpoint lost: %v %v", found, err)
	}
	faults.cleanupFailures.Store(1)
	if ok, err := rt.DiscardPaused(ctx); !ok || err == nil {
		t.Fatalf("post-commit failure: %v %v", ok, err)
	}
	if _, found, err := c.pendingState(ctx, saved.ID); err != nil || found {
		t.Fatalf("discarded task resumable: %v %v", found, err)
	}
	if result, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || result.Status != TaskDiscarded {
		t.Fatalf("discard: %v %v", result, err)
	}
	after, err := c.GetSession(ctx, saved.ID)
	if err != nil || strings.Count(string(after.History), "paused input") != 1 {
		t.Fatalf("history: %s %v", after.History, err)
	}
}
