package memory

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func digestOf(raw json.RawMessage) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func TestReplaceHistoryAndEnqueueTurnRejectsStalePreview(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()
	initial := json.RawMessage(`{"history":[1,2,3],"model_context":{"keep":true},"model_context_key":"keep","agent_context":{"keep":true}}`)
	if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: initial}); err != nil {
		t.Fatal(err)
	}
	queued := storage.QueuedTurn{SessionID: "s1", QueueID: "q1", ExecutionID: "e1", Request: json.RawMessage(`{"input":1}`)}
	_, _, _, dup, err := s.ReplaceHistoryAndEnqueueTurn(ctx, queued, "ws", json.RawMessage(`{"kind":"queued"}`),
		"sub1", []byte("submission-digest"), "stale-preview-digest", json.RawMessage(`[]`),
		func(storage.QueuedTurn) ([]byte, error) { return []byte(`{"ok":true}`), nil })
	if err == nil {
		t.Fatal("stale history preview was accepted")
	}
	if dup {
		t.Fatal("stale history preview must not be reported as a duplicate")
	}
	snap, err := s.Get(ctx, "s1", "ws")
	if err != nil {
		t.Fatal(err)
	}
	if string(snap.Data) != string(initial) {
		t.Fatalf("stale preview changed session data: %s", snap.Data)
	}
	turns, err := s.QueuedTurns(ctx, "s1")
	if err != nil || len(turns) != 0 {
		t.Fatalf("stale preview enqueued turns: %v, %v", turns, err)
	}
	events, err := s.RuntimeEventsAfter(ctx, "s1", 0, 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("stale preview appended events: %v, %v", events, err)
	}
	if _, found, err := s.TurnSubmission(ctx, "s1", "sub1", []byte("submission-digest")); err != nil || found {
		t.Fatalf("stale preview recorded a submission: found=%v error=%v", found, err)
	}
}

func TestReplaceHistoryAndEnqueueTurnAppliesOnce(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()
	initial := json.RawMessage(`{"history":[1,2,3],"model_context":{"old":true},"model_context_key":"old-key","agent_context":{"old":true},"title":"keep"}`)
	if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: initial}); err != nil {
		t.Fatal(err)
	}
	newHistory := json.RawMessage(`[{"role":"user","content":"rewritten"}]`)
	encodeCalls := 0
	encode := func(q storage.QueuedTurn) ([]byte, error) {
		encodeCalls++
		return json.Marshal(map[string]any{"queueId": q.QueueID, "position": q.Position, "executionId": q.ExecutionID})
	}
	queued := storage.QueuedTurn{SessionID: "s1", QueueID: "q1", ExecutionID: "e1", Request: json.RawMessage(`{"input":1}`)}
	q, cursor, result, dup, err := s.ReplaceHistoryAndEnqueueTurn(ctx, queued, "ws", json.RawMessage(`{"kind":"queued"}`),
		"sub1", []byte("submission-digest"), digestOf(json.RawMessage(`[1,2,3]`)), newHistory, encode)
	if err != nil || dup {
		t.Fatalf("replace = dup %v, error %v", dup, err)
	}
	if q.Position != 1 || q.Status != storage.QueuedTurnQueued || cursor == 0 || encodeCalls != 1 {
		t.Fatalf("replace = %+v, cursor %d, encode calls %d", q, cursor, encodeCalls)
	}
	if string(result) != `{"executionId":"e1","position":1,"queueId":"q1"}` {
		t.Fatalf("stored result = %s", result)
	}
	var saved map[string]json.RawMessage
	snap, err := s.Get(ctx, "s1", "ws")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(snap.Data, &saved); err != nil {
		t.Fatal(err)
	}
	if string(saved["history"]) != string(newHistory) {
		t.Fatalf("history = %s", saved["history"])
	}
	if string(saved["title"]) != `"keep"` {
		t.Fatalf("unrelated session field changed: %s", saved["title"])
	}
	for field, want := range map[string]string{"model_context": "null", "model_context_key": `""`, "agent_context": "null"} {
		if string(saved[field]) != want {
			t.Fatalf("%s = %s, want %s", field, saved[field], want)
		}
	}
	turns, err := s.QueuedTurns(ctx, "s1")
	if err != nil || len(turns) != 1 || turns[0].QueueID != "q1" {
		t.Fatalf("queued turns = %+v, %v", turns, err)
	}

	// A replay with the same submission identity returns the recorded result and
	// must not re-run the encoder or touch the session, queue, or event log.
	replayQueued := queued
	replayQueued.QueueID = "q-replay"
	_, replayCursor, replayResult, replayDup, err := s.ReplaceHistoryAndEnqueueTurn(ctx, replayQueued,
		"ws", json.RawMessage(`{"kind":"replayed"}`), "sub1", []byte("submission-digest"), "any-preview-digest",
		json.RawMessage(`[0]`), encode)
	if err != nil || !replayDup || replayCursor != 0 {
		t.Fatalf("replay = dup %v cursor %d error %v", replayDup, replayCursor, err)
	}
	if string(replayResult) != string(result) || encodeCalls != 1 {
		t.Fatalf("replay result = %s, encoder calls = %d", replayResult, encodeCalls)
	}
	after, err := s.Get(ctx, "s1", "ws")
	if err != nil {
		t.Fatal(err)
	}
	if string(after.Data) != string(snap.Data) {
		t.Fatalf("replay changed session data: %s", after.Data)
	}
	turns, _ = s.QueuedTurns(ctx, "s1")
	if len(turns) != 1 || turns[0].QueueID != "q1" {
		t.Fatalf("replay changed queued turns: %+v", turns)
	}
	events, _ := s.RuntimeEventsAfter(ctx, "s1", 0, 10)
	if len(events) != 1 || string(events[0].Payload) != `{"kind":"queued"}` {
		t.Fatalf("replay changed events: %+v", events)
	}

	// Reusing the submission id with different content stays a conflict.
	_, _, _, _, err = s.ReplaceHistoryAndEnqueueTurn(ctx, queued, "ws", json.RawMessage(`{"kind":"queued"}`),
		"sub1", []byte("other-digest"), digestOf(json.RawMessage(`[1,2,3]`)), newHistory, encode)
	if !errors.Is(err, storage.ErrSubmissionConflict) {
		t.Fatalf("conflicting submission error = %v", err)
	}
}

func TestReplaceHistoryAndEnqueueTurnIsAtomicOnFailure(t *testing.T) {
	ctx := context.Background()
	for name, encode := range map[string]func(storage.QueuedTurn) ([]byte, error){
		"encoder error":  func(storage.QueuedTurn) ([]byte, error) { return nil, errors.New("encode failed") },
		"invalid result": func(storage.QueuedTurn) ([]byte, error) { return []byte(`{`), nil },
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSessionStore()
			defer s.Close()
			initial := json.RawMessage(`{"history":[1,2,3],"model_context":{"keep":true}}`)
			if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: initial}); err != nil {
				t.Fatal(err)
			}
			queued := storage.QueuedTurn{SessionID: "s1", QueueID: "q1", ExecutionID: "e1", Request: json.RawMessage(`{"input":1}`)}
			_, _, _, _, err := s.ReplaceHistoryAndEnqueueTurn(ctx, queued, "ws", json.RawMessage(`{"kind":"queued"}`),
				"sub1", []byte("submission-digest"), digestOf(json.RawMessage(`[1,2,3]`)), json.RawMessage(`[]`), encode)
			if err == nil {
				t.Fatal("expected failure")
			}
			snap, _ := s.Get(ctx, "s1", "ws")
			if string(snap.Data) != string(initial) {
				t.Fatalf("failed replacement changed session data: %s", snap.Data)
			}
			turns, _ := s.QueuedTurns(ctx, "s1")
			if len(turns) != 0 {
				t.Fatalf("failed replacement enqueued turns: %+v", turns)
			}
			events, _ := s.RuntimeEventsAfter(ctx, "s1", 0, 10)
			if len(events) != 0 {
				t.Fatalf("failed replacement appended events: %+v", events)
			}
			if _, found, _ := s.TurnSubmission(ctx, "s1", "sub1", []byte("submission-digest")); found {
				t.Fatal("failed replacement recorded a submission")
			}
		})
	}
}

func TestReplaceHistoryAndEnqueueTurnHashesMissingHistoryAsNull(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()
	if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: json.RawMessage(`{"title":"no history field"}`)}); err != nil {
		t.Fatal(err)
	}
	queued := storage.QueuedTurn{SessionID: "s1", QueueID: "q1", ExecutionID: "e1", Request: json.RawMessage(`{"input":1}`)}
	_, _, _, _, err := s.ReplaceHistoryAndEnqueueTurn(ctx, queued, "ws", json.RawMessage(`{"kind":"queued"}`),
		"sub1", []byte("submission-digest"), digestOf(json.RawMessage(`null`)), json.RawMessage(`[]`),
		func(storage.QueuedTurn) ([]byte, error) { return []byte(`{"ok":true}`), nil })
	if err != nil {
		t.Fatalf("replacement with null history digest: %v", err)
	}
}
