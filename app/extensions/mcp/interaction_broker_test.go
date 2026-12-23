package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestInteractionBrokerFailsFastWhenUnavailable(t *testing.T) {
	broker := NewInteractionBroker(nil)
	for _, agentID := range []string{"lead", "lead/reader"} {
		ctx := tool.WithCallIdentity(context.Background(), tool.CallIdentity{SessionID: "s1", AgentID: agentID})
		_, err := broker.Request(ctx, agentID, "docs", json.RawMessage(`{"method":"elicitation/create"}`))
		if err == nil || !errors.Is(err, ErrInteractionUnsupported) {
			t.Fatalf("unavailable interaction for %q error = %v, want ErrInteractionUnsupported", agentID, err)
		}
	}
}

func TestInteractionBrokerRequestResolveRoundTrip(t *testing.T) {
	type emittedEvent struct {
		sessionID string
		eventType string
		payload   json.RawMessage
	}
	var mu sync.Mutex
	var events []emittedEvent
	broker := NewInteractionBroker(func(_ context.Context, sessionID, eventType string, payload json.RawMessage) {
		mu.Lock()
		events = append(events, emittedEvent{sessionID: sessionID, eventType: eventType, payload: append(json.RawMessage(nil), payload...)})
		mu.Unlock()
	})
	broker.SetSessionAvailable("s1", true)

	done := make(chan struct {
		resp json.RawMessage
		err  error
	}, 1)
	go func() {
		ctx := tool.WithCallIdentity(context.Background(), tool.CallIdentity{SessionID: "s1", AgentID: "lead"})
		resp, err := broker.Request(ctx, "lead", "docs", json.RawMessage(`{"method":"elicitation/create","secret":"abc"}`))
		done <- struct {
			resp json.RawMessage
			err  error
		}{resp: resp, err: err}
	}()

	var req InteractionRequest
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pending := broker.Pending("s1")
		if len(pending) == 1 {
			req = pending[0]
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if req.ID == "" || req.AgentID != "lead" || req.ServerName != "docs" {
		t.Fatalf("pending request = %#v", req)
	}
	if !strings.Contains(string(req.Request), `"secret":"abc"`) {
		t.Fatalf("pending request lost payload: %s", req.Request)
	}
	mu.Lock()
	if len(events) != 1 || events[0].eventType != EventInteractionRequired || strings.Contains(string(events[0].payload), "abc") {
		t.Fatalf("emitted events = %#v", events)
	}
	mu.Unlock()

	if err := broker.Resolve("other", req.ID, json.RawMessage(`{"action":"accept"}`)); err == nil {
		t.Fatal("resolved interaction from wrong session")
	}
	want := `{"action":"decline"}`
	if err := broker.Resolve("s1", req.ID, json.RawMessage(want)); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.err != nil || string(res.resp) != want {
			t.Fatalf("resolved result = %s, err = %v", res.resp, res.err)
		}
	case <-time.After(time.Second):
		t.Fatal("request did not return after Resolve")
	}
	if got := broker.Pending("s1"); len(got) != 0 {
		t.Fatalf("pending after resolve = %#v", got)
	}
}

func TestInteractionBrokerConcurrentSubagentsResolveIndependently(t *testing.T) {
	broker := NewInteractionBroker(nil)
	broker.SetSessionAvailable("s1", true)

	agentIDs := []string{"lead/reader", "lead/reviewer"}
	type outcome struct {
		agentID string
		resp    json.RawMessage
		err     error
	}
	results := make(chan outcome, len(agentIDs))
	for _, agentID := range agentIDs {
		go func(id string) {
			ctx := tool.WithCallIdentity(context.Background(), tool.CallIdentity{SessionID: "s1", AgentID: id})
			resp, err := broker.Request(ctx, id, "docs", json.RawMessage(`{"method":"elicitation/create"}`))
			results <- outcome{agentID: id, resp: resp, err: err}
		}(agentID)
	}

	var pending []InteractionRequest
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pending = broker.Pending("s1")
		if len(pending) == len(agentIDs) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(pending) != len(agentIDs) {
		t.Fatalf("pending count = %d, want %d", len(pending), len(agentIDs))
	}
	for _, req := range pending {
		if err := broker.Resolve("s1", req.ID, json.RawMessage(`{"answer":"`+req.AgentID+`"}`)); err != nil {
			t.Fatalf("resolve %s: %v", req.AgentID, err)
		}
	}
	got := make(map[string]string, len(agentIDs))
	for range agentIDs {
		select {
		case res := <-results:
			if res.err != nil {
				t.Fatalf("subagent %s error: %v", res.agentID, res.err)
			}
			got[res.agentID] = string(res.resp)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for subagent outcome")
		}
	}
	for _, id := range agentIDs {
		if want := `{"answer":"` + id + `"}`; got[id] != want {
			t.Errorf("agent %s got %s, want %s", id, got[id], want)
		}
	}
}

func TestInteractionBrokerCancelAndCloseCleanup(t *testing.T) {
	var mu sync.Mutex
	var eventTypes []string
	broker := NewInteractionBroker(func(_ context.Context, _, eventType string, _ json.RawMessage) {
		mu.Lock()
		eventTypes = append(eventTypes, eventType)
		mu.Unlock()
	})
	broker.SetSessionAvailable("s1", true)

	ctx, cancel := context.WithCancel(tool.WithCallIdentity(context.Background(), tool.CallIdentity{SessionID: "s1", AgentID: "lead/reader"}))
	cancelErr := make(chan error, 1)
	go func() {
		_, err := broker.Request(ctx, "lead/reader", "docs", json.RawMessage(`{"method":"elicitation/create"}`))
		cancelErr <- err
	}()
	deadline := time.Now().Add(time.Second)
	var firstID string
	for time.Now().Before(deadline) {
		if pending := broker.Pending("s1"); len(pending) == 1 {
			firstID = pending[0].ID
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if firstID == "" {
		t.Fatal("request did not become pending")
	}
	cancel()
	select {
	case err := <-cancelErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled request did not unblock")
	}
	if pending := broker.Pending("s1"); len(pending) != 0 {
		t.Fatalf("pending after cancel = %#v", pending)
	}
	if err := broker.Resolve("s1", firstID, json.RawMessage(`{"action":"accept"}`)); err == nil {
		t.Fatal("canceled interaction remained resolvable")
	}
	mu.Lock()
	if len(eventTypes) != 2 || eventTypes[0] != EventInteractionRequired || eventTypes[1] != EventInteractionCancelled {
		t.Fatalf("events = %#v", eventTypes)
	}
	mu.Unlock()

	closeErr := make(chan error, 1)
	go func() {
		c := tool.WithCallIdentity(context.Background(), tool.CallIdentity{SessionID: "s1", AgentID: "lead"})
		_, err := broker.Request(c, "lead", "docs", json.RawMessage(`{"method":"elicitation/create"}`))
		closeErr <- err
	}()
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(broker.Pending("s1")) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	broker.Close()
	select {
	case err := <-closeErr:
		if err == nil || !strings.Contains(err.Error(), "closing") {
			t.Fatalf("close error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock pending interaction")
	}
	c := tool.WithCallIdentity(context.Background(), tool.CallIdentity{SessionID: "s1", AgentID: "lead"})
	if _, err := broker.Request(c, "lead", "docs", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("request after Close error = %v", err)
	}
}
