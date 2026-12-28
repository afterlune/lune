package session

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestFieldMutationsAcrossStoresPreserveIndependentOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := a.Create(t.Context(), Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage(`{"history":["canonical"],"session_usage":{"requests":0}}`)}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, store := range []*Store{a, b} {
		wg.Go(func() {
			for i := 0; i < 20; i++ {
				if err := store.modifyFields(t.Context(), "s", "w", usageFields, func(raw json.RawMessage) (json.RawMessage, error) {
					var usage struct {
						SessionUsage struct {
							Requests int `json:"requests"`
						} `json:"session_usage"`
					}
					if err := json.Unmarshal(raw, &usage); err != nil {
						return nil, err
					}
					usage.SessionUsage.Requests++
					return json.Marshal(usage)
				}); err != nil {
					t.Error(err)
					return
				}
				if err := store.ModifySettings(t.Context(), "s", "w", replaceTestSettings(json.RawMessage(`{"model":"test"}`))); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	saved, err := a.Get(t.Context(), "s", "w")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		History      []string `json:"history"`
		SessionUsage struct {
			Requests int `json:"requests"`
		} `json:"session_usage"`
	}
	if err := json.Unmarshal(saved.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.SessionUsage.Requests != 40 || len(got.History) != 1 || got.History[0] != "canonical" {
		t.Fatalf("lost fields: %s", saved.Data)
	}
	if _, err := a.db.ExecContext(t.Context(), `DELETE FROM sessions WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	if err := b.ModifySettings(t.Context(), "s", "w", replaceTestSettings(json.RawMessage(`{}`))); err == nil {
		t.Fatal("deleted session resurrected")
	}
}

func TestFieldUpdatesPreserveJSONTypesAndRollbackInvalidMutation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Create(t.Context(), Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage(`{"history":["keep"],"other":{"untouched":true}}`)}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`"plain string"`, `true`, `3.5`, `null`, `[1,"two"]`, `{"nested":false}`} {
		if err := store.ModifySettings(t.Context(), "s", "w", replaceTestSettings(json.RawMessage(raw))); err != nil {
			t.Fatal(err)
		}
		saved, err := store.Get(t.Context(), "s", "w")
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(saved.Data, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields["settings"]) != raw || string(fields["history"]) != `["keep"]` || string(fields["other"]) != `{"untouched":true}` {
			t.Fatalf("type or ownership changed: %s", saved.Data)
		}
	}
	before, err := store.Get(t.Context(), "s", "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.modifyFields(t.Context(), "s", "w", usageFields, func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{"session_usage":`), nil }); err == nil {
		t.Fatal("malformed JSON accepted")
	}
	after, err := store.Get(t.Context(), "s", "w")
	if err != nil {
		t.Fatal(err)
	}
	if string(before.Data) != string(after.Data) {
		t.Fatal("invalid mutation partially committed")
	}
}

func TestReadUsageProjectsOnlyCounters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	data := json.RawMessage(`{"history":["ignored"],"settings":{},"task_usage":{},"agent_usage":{},"usage_requests":[],"session_usage":{"requests":1}}`)
	if err := store.Create(t.Context(), Snapshot{ID: "session", Workspace: "test", Data: data}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO usage_log(session_id,payload) VALUES('session','{"request":1}')`); err != nil {
		t.Fatal(err)
	}
	visited := 0
	err = ReadUsage(t.Context(), path, func(data json.RawMessage) error {
		visited++
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		if len(fields) != 2 || string(fields["usage_requests"]) != `[{"request":1}]` || string(fields["session_usage"]) != `{"requests":1}` {
			t.Fatal("unexpected usage projection")
		}
		return nil
	})
	if err != nil || visited != 1 {
		t.Fatalf("visited %d, error %v", visited, err)
	}
}

func TestUsageNotificationFailureRollsBack(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := t.Context()
	raw := json.RawMessage("{}")
	if err := s.Create(ctx, Snapshot{ID: "s", Workspace: "w", Data: raw}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("CREATE TRIGGER fail_notice BEFORE INSERT ON runtime_events BEGIN SELECT RAISE(ABORT, 'notice rejected'); END"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetExecutionTokenBudget(ctx, "s", "e", 200); err != nil {
		t.Fatal(err)
	}
	res, ok, err := s.ReserveExecutionTokens(ctx, "e", 50, 50)
	if err != nil || !ok {
		t.Fatal(err)
	}
	w := storage.UsageWrite{Key: storage.UsageKey{ExecutionID: "e", RequestID: "r"}, ReservationID: res.ID, ActualTokens: 20, Build: func(previous json.RawMessage, duplicate bool) (storage.UsageChange, error) {
		if duplicate {
			t.Fatal("failed transaction consumed key")
		}
		return storage.UsageChange{Projection: json.RawMessage(`{"session_usage":{"requests":1}}`), Record: raw, Event: raw}, nil
	}}
	if err := s.CommitUsage(ctx, "s", "w", w); err == nil {
		t.Fatal("failed event committed")
	}
	snap, err := s.Get(ctx, "s", "w")
	if err != nil || string(snap.Data) != "{}" {
		t.Fatal(err, snap)
	}
	if records, err := s.RecoverySnapshot(ctx, "s"); err != nil || len(records.Usage) > 0 || records.Reservations["e"] != (storage.ReservationCounts{Reserved: 1}) {
		t.Fatal(err, records)
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_notice"); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitUsage(ctx, "s", "w", w); err != nil {
		t.Fatal(err)
	}
	if records, err := s.RecoverySnapshot(ctx, "s"); err != nil || records.Reservations["e"] != (storage.ReservationCounts{Reserved: 1, Settled: 1, Tokens: 20}) {
		t.Fatal(err, records.Reservations)
	}
}

func replaceTestSettings(value json.RawMessage) func(json.RawMessage) (json.RawMessage, error) {
	return func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]json.RawMessage{storage.FieldSettings: value})
	}
}
