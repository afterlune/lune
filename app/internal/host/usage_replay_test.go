package core

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

func TestUsageRetryBeyondReadWindow(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var s storage.SessionStore = memory.NewSessionStore()
			if backend == "sqlite" {
				db, err := session.Open(t.TempDir() + "/usage.db")
				if err != nil {
					t.Fatal(err)
				}
				s = db
			}
			defer s.Close()
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage("{}")}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i <= 202; i++ {
				r := UsageRecord{ExecutionID: "execution", RequestID: fmt.Sprint(i % 202), RequestAttempt: 1, AgentID: "lead", Usage: Usage{InputTokens: 3}}
				if _, err := saveUsage(ctx, s, "w", "s", r, 0); err != nil {
					t.Fatal(err)
				}
			}
			snap, err := s.Get(ctx, "s", "w")
			if err != nil {
				t.Fatal(err)
			}
			var view Session
			if err := json.Unmarshal(snap.Data, &view); err != nil {
				t.Fatal(err)
			}
			events, err := s.RuntimeEventsAfter(ctx, "s", 0, 1000)
			if err != nil || len(events) != 202 {
				t.Fatal("duplicate or missing usage events", len(events), err)
			}
			snap1, err := s.RecoverySnapshot(ctx, "s")
			records := snap1.Usage
			if err != nil || len(records) != 202 {
				t.Fatal("wrong history", len(records), err)
			}
			projected, err := replayUsage(records)
			if err != nil || projected.SessionUsage.Total != 606 || projected.UsageRequests[0].Request != 3 {
				t.Fatal("invalid replay", err)
			}
			if err := s.ResetTaskUsage(ctx, "s", "w"); err != nil {
				t.Fatal(err)
			}
			snap1, err = s.RecoverySnapshot(ctx, "s")
			records = snap1.Usage
			if err != nil {
				t.Fatal(err)
			}
			projected, err = replayUsage(records)
			if err != nil || projected.TaskUsage.Total != 0 || projected.SessionUsage.Total != 606 {
				t.Fatal("wrong task reset", err)
			}
			if _, err := replayUsage(records[1:]); err == nil {
				t.Fatal("accepted missing request")
			}
			if view.SessionUsage.Requests != 202 || view.TaskUsage.Total != 606 || len(view.UsageRequests) != 200 {
				t.Fatalf("requests=%d total=%d window=%d", view.SessionUsage.Requests, view.TaskUsage.Total, len(view.UsageRequests))
			}
		})
	}
}

func TestMixedUsageRestoresAllAttemptsOnce(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/usage.db"
	db, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	attempts := []UsageRecord{
		{RequestID: "turn", AgentID: "lead", RequestAttempt: 1, Purpose: UsagePurposeMain, Failed: true},
		{RequestID: "turn", AgentID: "lead", RequestAttempt: 2, Purpose: UsagePurposeMain, Usage: Usage{InputTokens: 100, OutputTokens: 4}},
		{RequestID: "turn", AgentID: "child", RequestAttempt: 1, Purpose: UsagePurposeMain, Usage: Usage{InputTokens: 70, OutputTokens: 8}},
		{RequestID: "summary", AgentID: "lead", RequestAttempt: 1, Purpose: UsagePurposeCompaction, Usage: Usage{InputTokens: 32, OutputTokens: 6}},
	}
	for _, rec := range attempts {
		rec.ExecutionID = "e"
		if _, err := saveUsage(ctx, db, "w", "s", rec, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	retry := attempts[1]
	retry.ExecutionID = "e"
	if _, err := saveUsage(ctx, reopened, "w", "s", retry, 0); err != nil {
		t.Fatal(err)
	}
	snap, err := reopened.RecoverySnapshot(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	view, err := replayUsage(snap.Usage)
	if err != nil {
		t.Fatal(err)
	}
	for _, total := range []UsageTotals{view.TaskUsage, view.SessionUsage} {
		if total.Total != 220 || total.Requests != 4 || total.Measured != 3 || total.Unconfirmed != 1 {
			t.Fatalf("lost or duplicated cost: %+v", total)
		}
	}
	if view.AgentUsage["lead"].Total != 142 || view.AgentUsage["child"].Total != 78 || view.UsageRequests[3].Purpose != UsagePurposeCompaction {
		t.Fatal("wrong request ownership")
	}
}
