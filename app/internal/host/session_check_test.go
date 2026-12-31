package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

func TestCheckAndRepairUsage(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var s interface {
				storage.SessionStore
				RepairUsage(context.Context, string, storage.UsageRebuilder) error
			} = memory.NewSessionStore()
			if backend == "sqlite" {
				db, err := session.Open(t.TempDir() + "/state.db")
				if err != nil {
					t.Fatal(err)
				}
				s = db
			}
			defer s.Close()
			data, _ := json.Marshal(Session{ID: "s", Workspace: "w", Title: "keep", DataVersion: CurrentSessionDataVersion})
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: data}); err != nil {
				t.Fatal(err)
			}
			if _, err := saveUsage(ctx, s, "w", "s", UsageRecord{RequestID: "r", ExecutionID: "e", Usage: Usage{InputTokens: 7}}, 0); err != nil {
				t.Fatal(err)
			}
			snapshot := func() storage.RecoverySnapshot {
				v, err := s.RecoverySnapshot(ctx, "s")
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			if err := CheckSession(snapshot()); err != nil {
				t.Fatal(err)
			}
			if err := s.RepairUsage(ctx, "s", func(storage.RecoverySnapshot) (json.RawMessage, error) { return json.Marshal(usageView{}) }); err != nil {
				t.Fatal(err)
			}
			if err := CheckSession(snapshot()); err == nil {
				t.Fatal("accepted stale projection")
			}
			failure := errors.New("rollback")
			err := s.RepairUsage(ctx, "s", func(v storage.RecoverySnapshot) (json.RawMessage, error) {
				data, _ := RebuildUsage(v)
				return data, failure
			})
			if !errors.Is(err, failure) || CheckSession(snapshot()) == nil {
				t.Fatal("partial repair")
			}
			if err = s.RepairUsage(ctx, "s", RebuildUsage); err != nil {
				t.Fatal(err)
			}
			if err = CheckSession(snapshot()); err != nil {
				t.Fatal(err)
			}
			events, err := s.RuntimeEventsAfter(ctx, "s", 0, 10)
			if err != nil || len(events) != 1 {
				t.Fatal("repair emitted events", err)
			}
			saved, err := s.Get(ctx, "s", "w")
			var got Session
			if err != nil || json.Unmarshal(saved.Data, &got) != nil || got.Title != "keep" || got.SessionUsage.Input != 7 {
				t.Fatal("changed unrelated fields or incorrect usage", err)
			}
			for _, damage := range []func(*storage.RecoverySnapshot){
				func(v *storage.RecoverySnapshot) { v.UsageKeys[0].RequestID = "different" },
				func(v *storage.RecoverySnapshot) {
					v.UsageKeys = append(v.UsageKeys, v.UsageKeys[0])
					v.Usage = append(v.Usage, json.RawMessage(`{"request":2,"request_id":"r","execution_id":"e"}`))
				},
				func(v *storage.RecoverySnapshot) { v.Terminal["e"] = "completed" },
				func(v *storage.RecoverySnapshot) {
					v.Reservations["e"] = storage.ReservationCounts{Reserved: 1, Settled: 1, Tokens: 99}
				},
			} {
				v := snapshot()
				damage(&v)
				if _, err := RebuildUsage(v); err == nil {
					t.Fatal("accepted conflicting evidence")
				}
			}
		})
	}
}

func TestUnsentBudgetSettlement(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var s storage.SessionStore = memory.NewSessionStore()
			if backend == "sqlite" {
				db, err := session.Open(t.TempDir() + "/retry.db")
				if err != nil {
					t.Fatal(err)
				}
				s = db
			}
			defer s.Close()
			data, _ := json.Marshal(Session{ID: "s", Workspace: "w", DataVersion: CurrentSessionDataVersion})
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: data}); err != nil {
				t.Fatal(err)
			}
			if err := s.SetExecutionTokenBudget(ctx, "s", "e", 100); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a", "b", "c"} {
				r, ok, err := s.ReserveExecutionTokens(ctx, "e", 50, 50)
				if err != nil || !ok {
					t.Fatal("lost budget", id, err)
				}
				if _, err := saveUsage(ctx, s, "w", "s", UsageRecord{RequestID: id, ExecutionID: "e", Failed: true, Unsent: true}, r.ID); err != nil {
					t.Fatal(err)
				}
			}
			v, err := s.RecoverySnapshot(ctx, "s")
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckSession(v); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 50, 50); err != nil || !ok {
				t.Fatal("budget unavailable", err)
			}
			if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 1, 1); err != nil || ok {
				t.Fatal("unknown costs were released", err)
			}
		})
	}
}
