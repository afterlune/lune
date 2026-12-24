package goals

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/ext"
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

	reg := store.Registration()
	if reg.Tool.Definition().Name != "update_goal" || reg.Metadata.ReadOnly || reg.Metadata.PermissionClass != publictool.PermissionSessionControl {
		t.Fatalf("unexpected registration: %#v", reg)
	}
	workerCtx := publictool.WithCallIdentity(ctx, publictool.CallIdentity{SessionID: "s1", ExecutionID: "e1", AgentID: "worker"})
	if res := reg.Tool.Run(workerCtx, json.RawMessage(`{"status":"complete","reason":"done"}`)); res.Err == nil {
		t.Fatal("worker was allowed to call update_goal")
	}
	leadCtx := publictool.WithCallIdentity(ctx, publictool.CallIdentity{SessionID: "s1", ExecutionID: "e1", AgentID: "lead"})
	stale := ext.WithTurnState(leadCtx, referenceState("s1", &Goal{ID: "g1", Revision: 2}, false))
	leadCtx = ext.WithTurnState(leadCtx, referenceState("s1", g, true))
	if res := reg.Tool.Run(stale, json.RawMessage(`{"status":"blocked","reason":"changed"}`)); !errors.Is(res.Err, ErrStaleGoal) {
		t.Fatalf("stale update: %v", res.Err)
	}
	res := reg.Tool.Run(leadCtx, json.RawMessage(`{"status":"complete","reason":"verified"}`))
	if res.Err != nil || !strings.Contains(res.Output, `"complete"`) {
		t.Fatalf("update_goal failed: res=%#v", res)
	}
}

func TestGoalRuntimeSectionTracksStore(t *testing.T) {
	ctx := context.Background()
	store := NewStore(storageMemory.NewSessionStore())
	c := Contributor{Store: store}
	check := func(want string) {
		t.Helper()
		got, err := c.ContributeContext(ctx, ext.ContextRequest{SessionID: "s1"})
		if err != nil || got.RuntimeSection != want {
			t.Fatalf("got %q, %v, want %q", got.RuntimeSection, err, want)
		}
	}
	set := func(g *Goal) {
		t.Helper()
		if _, err := store.Mutate(ctx, "s1", "", func(*Goal) (*Goal, error) { return g, nil }); err != nil {
			t.Fatal(err)
		}
	}
	check("")
	g := &Goal{ID: "g1", Status: StatusActive, Objective: "Ship"}
	set(g)
	check("Active goal: Ship\nToken usage: unavailable")
	budget := int64(500)
	g.TokenBudget = &budget
	g.TokensUsed, g.CachedTokens, g.Estimated = 31, 9, true
	set(g)
	const usage = "\nToken budget: 500\nToken usage: 31 uncached, 9 cached (estimated)"
	check("Active goal: Ship" + usage)
	for _, status := range []Status{StatusPaused, StatusBlocked, StatusBudgetLimited, StatusComplete} {
		g.Status, g.StopReason = status, "stopped"
		set(g)
		check("Goal status: " + string(status) + " (inactive, do not continue)\nObjective: \"Ship\"" + usage + "\nStop reason: \"stopped\"")
	}
	set(nil)
	check("")
}

func TestGoalUpdateContract(t *testing.T) {
	got := (goalTool{}).Definition().Description
	if got != "Only the lead agent can mark the active goal complete after verifying the entire objective, or blocked when progress requires user input or an external change. A concrete reason is required." {
		t.Fatalf("unexpected goal guidance: %q", got)
	}
}
