package session

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestAdmitToolApprovalAtomic(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const id, workspace, execution = "session", "/workspace", "execution"
	if err := store.Create(ctx, Snapshot{ID: id, Workspace: workspace, Data: json.RawMessage(`{"approvals":[],"path_grants":[]}`)}); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.EnqueueTurn(ctx, QueuedTurn{SessionID: id, ExecutionID: execution, QueueID: "q", Request: json.RawMessage(`{}`)}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := store.ClaimNextQueuedTurn(ctx, id); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	input := ResumeInput{RunID: "run", InvocationID: "inv", CallID: "call"}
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
			inserted, err := store.AdmitToolApproval(context.Background(), id, workspace, execution, response, mutate)
			results <- outcome{allow, inserted, err}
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
	if inserted, err := store.AdmitToolApproval(ctx, id, workspace, execution, input, func(json.RawMessage) (json.RawMessage, error) {
		t.Fatal("an identical retry must not mutate grants")
		return nil, nil
	}); inserted || err != nil {
		t.Fatalf("retry = %v, %v", inserted, err)
	}

	// Fail the receipt write after the grant update, and verify both roll back.
	if _, err := store.db.Exec(`CREATE TRIGGER fail_approval BEFORE INSERT ON resume_inputs
		WHEN NEW.call_id = 'rollback' BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	input.CallID = "rollback"
	changed := func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"approvals":[{"tool":"rollback"}],"path_grants":[]}`), nil
	}
	if inserted, err := store.AdmitToolApproval(ctx, id, workspace, execution, input, changed); inserted || err == nil {
		t.Fatalf("injected failure = %v, %v", inserted, err)
	}
	got, err := store.Get(ctx, id, workspace)
	if err != nil || string(got.Data) != string(saved.Data) {
		t.Fatalf("authorization changed after rollback: %#v, %v", got, err)
	}
	if exists, err := store.HasResumeInput(ctx, id, input.RunID, input.InvocationID, input.CallID); exists || err != nil {
		t.Fatalf("rollback receipt exists=%t, error=%v", exists, err)
	}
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
					ok, err := s.AdmitToolApproval(ctx, "s", "w", tc.name, ResumeInput{RunID: "run", InvocationID: tc.name, CallID: "approval", Payload: []byte("true")}, func(current json.RawMessage) (json.RawMessage, error) { invoked = true; return current, nil })
					if (err == nil) != tc.allow || ok != tc.allow || invoked != tc.allow {
						t.Fatalf("inserted=%t mutated=%t err=%v", ok, invoked, err)
					}
				})
			}
		})
	}
}
