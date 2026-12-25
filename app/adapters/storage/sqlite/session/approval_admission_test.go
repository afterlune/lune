package session

import (
	"encoding/json"
	"github.com/afterlune/lune/app/internal/host/storage"

	"testing"
)

func TestAdmitToolApprovalAtomic(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			store := completionStore(t, backend)
			const id, workspace, execution = "session", "/workspace", "execution"
			if err := store.Create(ctx, Snapshot{ID: id, Workspace: workspace, Data: json.RawMessage(`{"approvals":[],"path_grants":[]}`)}); err != nil {
				t.Fatal(err)
			}
			_, _, err := store.EnqueueTurn(ctx, QueuedTurn{SessionID: id, ExecutionID: execution, QueueID: "q", Request: json.RawMessage(`{}`)}, json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimNextQueuedTurn(ctx, id); err != nil || !claimed {
				t.Fatalf("claim = %v, %v", claimed, err)
			}
			base := approvalAdmission(t, store, id, workspace, execution)
			input := *base.Reply
			grant := func(json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{"approvals":[{"tool":"fixture"}],"path_grants":[{"path":"/x","access":"read"}]}`), nil
			}
			type outcome struct {
				allow    bool
				inserted bool
				err      error
			}
			start := make(chan struct{})
			results := make(chan outcome, 2)
			for _, allow := range []bool{false, true} {
				go func() {
					<-start
					response := input
					var mutate func(json.RawMessage) (json.RawMessage, error)
					response.Payload = []byte(`{"decision":"deny"}`)
					if allow {
						response.Payload = []byte(`{"decision":"allow_session"}`)
						mutate = grant
					}
					admission := base
					admission.Reply = &response
					admission.Grant = mutate
					_, err := store.AdmitResume(ctx, admission)
					results <- outcome{allow, err == nil, err}
				}()
			}
			close(start)
			a, b := <-results, <-results
			if !a.inserted {
				a, b = b, a
			}
			if !a.inserted || a.err != nil || b.inserted || b.err == nil {
				t.Fatalf("decisions = %#v and %#v", a, b)
			}
			saved, err := store.Get(ctx, id, workspace)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string][]json.RawMessage
			if err := json.Unmarshal(saved.Data, &fields); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"approvals", "path_grants"} {
				if (len(fields[field]) > 0) != a.allow {
					t.Fatalf("%s = %s, winner allowed=%t", field, saved.Data, a.allow)
				}
			}

			input.Payload = []byte(`{"decision":"deny"}`)
			if a.allow {
				input.Payload = []byte(`{"decision":"allow_session"}`)
			}
			base.Reply = &input
			base.Grant = func(json.RawMessage) (json.RawMessage, error) {
				t.Fatal("an identical retry must not mutate grants")
				return nil, nil
			}
			if _, err := store.AdmitResume(ctx, base); err == nil {
				t.Fatal("accepted stale decision twice")
			}
		})
	}
}

func approvalAdmission(t *testing.T, s storage.SessionStore, id, workspace, execution string) storage.ResumeAdmission {
	t.Helper()
	ctx := t.Context()
	q, found, err := s.QueuedTurnByExecutionID(ctx, id, execution)
	if err != nil || !found {
		t.Fatal("missing queue", err)
	}
	run := storage.SessionRunID(id)
	if err = s.SaveCheckpoint(ctx, storage.Checkpoint{RunID: run, ExecutionID: execution, Revision: 1, Payload: json.RawMessage(`{"Wait":"tool_approval","WaitOwner":"inv","Steps":1}`)}, nil); err != nil {
		t.Fatal(err)
	}
	a := storage.ResumeAdmission{Workspace: workspace, Expected: storage.CheckpointRef{SessionID: id, RunID: run, ExecutionID: execution, Revision: 1}, Wait: "tool_approval", Previous: &q, Turn: q, Reply: &ResumeInput{RunID: run, InvocationID: "inv", CallID: "inv:1", Payload: []byte("true")}, Event: []byte("{}")}
	a.Turn.Status = storage.QueuedTurnQueued
	a.Turn.Request = []byte(`{"resume":true}`)
	return a
}

func TestQueuedApprovalRequiresExplicitResume(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			s := completionStore(t, backend)
			ctx := t.Context()
			if err := s.Create(ctx, Snapshot{ID: "s", Workspace: "w", Data: []byte("{}")}); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, request string
				allow         bool
			}{
				{"ordinary", `{}`, false}, {"resume", `{"input":"x","resume":true}`, true}, {"false", `{"resume":false}`, false},
				{"numeric", `{"resume":1}`, false}, {"string", `{"resume":"true"}`, false}, {"nested", `{"input":{"resume":true}}`, false},
				{"case", `{"Resume":true}`, false}, {"duplicate", `{"resume":false,"resume":true}`, false},
				{"ambiguous", `{"resume":true,"Resume":false}`, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					q := QueuedTurn{SessionID: "s", ExecutionID: tc.name, QueueID: tc.name, Request: []byte(tc.request)}
					if _, _, err := s.EnqueueTurn(ctx, q, []byte("{}")); err != nil {
						t.Fatal(err)
					}
					invoked := false
					a := approvalAdmission(t, s, "s", "w", tc.name)
					a.Grant = func(current json.RawMessage) (json.RawMessage, error) { invoked = true; return current, nil }
					_, err := s.AdmitResume(ctx, a)
					if (err == nil) != tc.allow || invoked != tc.allow {
						t.Fatalf("mutated=%t err=%v", invoked, err)
					}
					if err := s.DeleteCheckpoint(ctx, a.Expected.RunID, tc.name, 1); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}
