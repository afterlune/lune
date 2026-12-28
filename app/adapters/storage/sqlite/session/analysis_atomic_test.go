package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestAnalysisMetadataRollsBackWhenQueueInsertFails(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	version := time.Now()
	if err := store.Create(ctx, Snapshot{
		ID: "source", Workspace: "workspace", UpdatedAt: version, Data: json.RawMessage(`{"history":null}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_analysis_queue BEFORE INSERT ON queued_turn_inputs BEGIN SELECT RAISE(ABORT, 'queue rejected'); END`); err != nil {
		t.Fatal(err)
	}
	queued := QueuedTurn{
		SessionID: "analysis", QueueID: "queue", ExecutionID: "execution",
		Request: json.RawMessage(`{"input":"review"}`), Status: QueuedTurnQueued,
	}
	_, _, _, _, err := store.EnqueueDerivedTurn(
		ctx, queued, json.RawMessage(`{"kind":"task_queued"}`), "submission", []byte("digest"),
		func(QueuedTurn) ([]byte, error) { return []byte(`{"executionId":"execution"}`), nil },
		storage.TurnSource{SessionID: "source", Workspace: "workspace", UpdatedAt: version, Target: &Snapshot{ID: "analysis", Workspace: "workspace", Data: json.RawMessage(`{"analysis":{"kind":"review"}}`)}},
	)
	if err == nil || !strings.Contains(err.Error(), "enqueue turn") {
		t.Fatalf("failed queue insert error = %v", err)
	}
	if _, err := store.Get(ctx, "analysis", "workspace"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("analysis session survived rollback: %v", err)
	}
	var queuedCount, eventCount, submissionCount int
	for query, target := range map[string]*int{
		`SELECT count(*) FROM queued_turn_inputs WHERE session_id = 'analysis'`:  &queuedCount,
		`SELECT count(*) FROM runtime_events WHERE session_id = 'analysis'`:      &eventCount,
		`SELECT count(*) FROM turn_submission_dedup WHERE session_id = 'source'`: &submissionCount,
	} {
		if err := store.db.QueryRow(query).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if queuedCount != 0 || eventCount != 0 || submissionCount != 0 {
		t.Fatalf("partial queue transaction: queued=%d events=%d submissions=%d", queuedCount, eventCount, submissionCount)
	}
}

func TestDerivedTurnCommit(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var s storage.SessionStore
			if backend == "memory" {
				s = memory.NewSessionStore()
			} else {
				s, _ = openTestStore(t)
			}
			source := storage.TurnSource{SessionID: "s", Workspace: "w", UpdatedAt: time.Now(), RequireIdle: true}
			if err := s.Create(ctx, Snapshot{ID: "s", Workspace: "w", UpdatedAt: source.UpdatedAt, Data: json.RawMessage("{}")}); err != nil {
				t.Fatal(err)
			}
			submit := func(target string, version time.Time, id, digest string, fail bool) (string, error) {
				q := QueuedTurn{SessionID: target, ExecutionID: "e", QueueID: "q", Request: json.RawMessage("{}")}
				ref := source
				ref.UpdatedAt = version
				ref.Target = &Snapshot{ID: target, Workspace: "w", Data: json.RawMessage(`{"analysis":{"kind":"review"}}`)}
				_, _, data, _, err := s.EnqueueDerivedTurn(ctx, q, json.RawMessage("{}"), id, []byte(digest), func(q QueuedTurn) ([]byte, error) {
					if fail {
						return nil, errors.New("encode failed")
					}
					return json.Marshal(q.SessionID)
				}, ref)
				return string(data), err
			}
			if _, err := submit("abort", source.UpdatedAt, "action", "a", true); err == nil {
				t.Fatal("expected rollback")
			}
			if _, err := s.Get(ctx, "abort", "w"); !errors.Is(err, storage.ErrNotFound) {
				t.Fatal(err)
			}
			if _, ok, err := s.TurnSubmission(ctx, "s", "action", []byte("a")); ok || err != nil {
				t.Fatal(ok, err)
			}
			if _, err := submit("stale", source.UpdatedAt.Add(time.Second), "action", "a", false); !errors.Is(err, storage.ErrSourceChanged) {
				t.Fatal(err)
			}
			results := make(chan string, 8)
			for i := range 8 {
				go func() {
					got, err := submit(fmt.Sprint("t", i), source.UpdatedAt, "action", "a", false)
					if err != nil {
						t.Error(err)
					}
					results <- got
				}()
			}
			first := <-results
			for range 7 {
				if got := <-results; got != first {
					t.Fatal(first, got)
				}
			}
			var target string
			if err := json.Unmarshal([]byte(first), &target); err != nil {
				t.Fatal(err)
			}
			if all, err := s.List(ctx, "w", 20, true); err != nil || len(all) != 2 {
				t.Fatal(len(all), err)
			}
			if queue, err := s.QueuedTurns(ctx, target); err != nil || len(queue) != 1 {
				t.Fatal(queue, err)
			}
			if cursor, err := s.LatestRuntimeEventCursor(ctx, target); err != nil || cursor == 0 {
				t.Fatal(cursor, err)
			}
			if got, err := submit("unused", source.UpdatedAt.Add(time.Second), "action", "a", false); err != nil || got != first {
				t.Fatal(got, err)
			}
			if _, err := submit("unused", source.UpdatedAt, "action", "b", false); !errors.Is(err, storage.ErrSubmissionConflict) {
				t.Fatal(err)
			}
			if got, err := submit("again", source.UpdatedAt, "new", "a", false); err != nil || got == first {
				t.Fatal(got, err)
			}
		})
	}
}
