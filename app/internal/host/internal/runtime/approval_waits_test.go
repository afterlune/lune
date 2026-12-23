package runtime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestApprovalWaitsWithoutSubscriberAndCanBeResolvedAfterReconnect(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{})
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	callCtx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: saved.ID, TaskID: "task", ExecutionID: "execution"})
	approvalDone := make(chan bool, 1)
	go func() {
		approvalDone <- (client.requestApprovalDecision(callCtx, toolPermissionRequestForTest()) != publictool.ApprovalDeny)
	}()
	deadline := time.Now().Add(5 * time.Second)
	var pending []PendingRequest
	for time.Now().Before(deadline) {
		pending, err = runtime.PendingRequests(context.Background())
		if err == nil && len(pending) == 1 && pending[0].Approval != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || len(pending) != 1 || pending[0].Approval == nil {
		t.Fatalf("pending approval without subscriber = %#v, error=%v", pending, err)
	}
	select {
	case approved := <-approvalDone:
		t.Fatalf("approval completed before host resolution: %t", approved)
	default:
	}
	streamCtx, cancelStream := context.WithCancel(context.Background())
	stream, err := runtime.SubscribeEvents(streamCtx, 0)
	if err != nil {
		cancelStream()
		t.Fatal(err)
	}
	defer func() {
		cancelStream()
		for range stream {
		}
	}()
	select {
	case event := <-stream:
		if event.Kind != EventApprovalRequired || event.Approval == nil || event.Approval.ID != pending[0].Approval.ID || string(event.Approval.Arguments) != "null" {
			t.Fatalf("replayed safe approval event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("approval event was not replayed after reconnect")
	}
	if err := runtime.ResolveApprovalDecision(context.Background(), pending[0].Approval.ID, publictool.ApprovalAllowOnce); err != nil {
		t.Fatal(err)
	}
	select {
	case approved := <-approvalDone:
		if !approved {
			t.Fatal("approval returned false after explicit resolution")
		}
	case <-time.After(time.Second):
		t.Fatal("approval wait did not return after explicit resolution")
	}
	saved, err = client.GetSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Approvals) != 0 {
		t.Fatalf("one-time approval was persisted for the session: %#v", saved.Approvals)
	}
}
