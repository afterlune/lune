package goals

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestGoalStoreMutateReceiptAndTools(t *testing.T) {
	mem := storageMemory.NewSessionStore()
	store := NewStore(mem)
	ctx := context.Background()

	g, err := store.Mutate(ctx, "s1", "rcpt-1", func(_ *Goal) (*Goal, error) {
		return &Goal{
			ID:        "g1",
			Revision:  1,
			Objective: "Ship microkernel",
			Status:    StatusActive,
			UpdatedAt: time.Now().UTC(),
		}, nil
	})
	if err != nil || g == nil || g.ID != "g1" {
		t.Fatalf("Mutate create: g=%#v err=%v", g, err)
	}

	// Duplicate receiptKey must not re-run mutation.
	called := false
	if _, err := store.Mutate(ctx, "s1", "rcpt-1", func(cur *Goal) (*Goal, error) {
		called = true
		return cur, nil
	}); err != nil {
		t.Fatalf("duplicate receipt: %v", err)
	}
	if called {
		t.Fatal("duplicate receiptKey re-ran goal mutation")
	}

	// Verify byte-stable tool registrations and update_goal lead-only guard.
	regs := store.Tools(func(string) (string, int64) { return "g1", 1 })
	if len(regs) != 2 || regs[0].Tool.Definition().Name != "get_goal" || regs[1].Tool.Definition().Name != "update_goal" {
		t.Fatalf("unexpected registrations: %#v", regs)
	}
	workerCtx := publictool.WithCallIdentity(ctx, publictool.CallIdentity{SessionID: "s1", ExecutionID: "e1", AgentID: "worker"})
	if res := regs[1].Tool.Run(workerCtx, json.RawMessage(`{"status":"complete","reason":"done"}`)); res.Err == nil {
		t.Fatal("worker was allowed to call update_goal")
	}
	leadCtx := publictool.WithCallIdentity(ctx, publictool.CallIdentity{SessionID: "s1", ExecutionID: "e1", AgentID: "lead"})
	res := regs[1].Tool.Run(leadCtx, json.RawMessage(`{"status":"complete","reason":"verified"}`))
	if res.Err != nil || !strings.Contains(res.Output, `"complete"`) {
		t.Fatalf("update_goal failed: res=%#v", res)
	}
}
