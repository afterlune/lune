package team

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	graphmemory "github.com/afterlune/luneGraph/checkpoint/memory"
)

func TestTeamRunnerFanOutAndJoin(t *testing.T) {
	store, err := graphmemory.New[graphState](graph.JSONClone[graphState])
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(Options{
		Profiles:    []string{"fast"},
		MaxChildren: 4,
		MaxParallel: 2,
		Store:       store,
		RunMember: func(_ context.Context, mode string, a Assignment) (MemberResult, error) {
			return MemberResult{ID: a.ID, Model: a.Model, ContextMode: mode, Text: "done:" + a.Task}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := r.Registration()
	if reg.Tool.Definition().Name != ToolName {
		t.Fatalf("unexpected tool name: %s", reg.Tool.Definition().Name)
	}
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{ExecutionID: "exec-1", InvocationID: "call-1"})
	res := reg.Tool.Run(ctx, json.RawMessage(`{"mode":"task","tasks":[{"id":"a","model":"fast","task":"t1"},{"id":"b","model":"fast","task":"t2"}],"minimum_successes":null}`))
	if res.Err != nil {
		t.Fatalf("Run: %v", res.Err)
	}
	if !strings.Contains(res.Output, `"run_id":"team:exec-1:call-1"`) || !strings.Contains(res.Output, `"done:t1"`) || !strings.Contains(res.Output, `"done:t2"`) {
		t.Fatalf("unexpected output: %s", res.Output)
	}
}

func TestTeamRunnerAsyncDispatchSuspends(t *testing.T) {
	r, err := NewRunner(Options{
		Profiles:      []string{"fast"},
		AsyncDispatch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{ExecutionID: "exec-2", InvocationID: "call-2"})
	res := r.Registration().Tool.Run(ctx, json.RawMessage(`{"mode":"task","tasks":[{"id":"a","model":"fast","task":"t1"}],"minimum_successes":0}`))
	var suspend *publictool.SuspendError
	if !errors.As(res.Err, &suspend) {
		t.Fatalf("expected SuspendError, got %v", res.Err)
	}
	if suspend.Kind != WaitKindDispatch || suspend.WaitID != "team:exec-2:call-2" {
		t.Fatalf("unexpected suspend: %+v", suspend)
	}
}

func TestTeamRunnerDefaultStoreDepthAndUpdateConfig(t *testing.T) {
	var seenDepth int
	r, err := NewRunner(Options{
		Profiles:    []string{"fast"},
		MaxChildren: 2,
		MaxDepth:    1,
		RunMember: func(ctx context.Context, mode string, a Assignment) (MemberResult, error) {
			seenDepth = teamDepthFromContext(ctx)
			return MemberResult{ID: a.ID, Model: a.Model, ContextMode: mode, Text: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{ExecutionID: "exec-d", InvocationID: "call-d"})
	args := json.RawMessage(`{"mode":"task","tasks":[{"id":"a","model":"fast","task":"t1"}],"minimum_successes":null}`)
	if res := r.Registration().Tool.Run(ctx, args); res.Err != nil {
		t.Fatalf("depth 0 failed: %v", res.Err)
	}
	if seenDepth != 1 {
		t.Fatalf("member saw depth %d, want 1", seenDepth)
	}
	if res := r.Registration().Tool.Run(withTeamDepth(ctx, 1), args); res.Err == nil || !strings.Contains(res.Err.Error(), "depth") {
		t.Fatalf("expected depth limit error, got %v", res.Err)
	}

	r.UpdateConfig(Config{MaxChildrenPerAgent: 1, MaxDepth: 3}, 4, []string{"fast", "smart"})
	if got := r.Config(); got.MaxChildrenPerAgent != 1 || got.MaxDepth != 3 {
		t.Fatalf("Config() = %+v", got)
	}
	twoTasks := json.RawMessage(`{"mode":"task","tasks":[{"id":"a","model":"fast","task":"t1"},{"id":"b","model":"smart","task":"t2"}],"minimum_successes":null}`)
	if res := r.Registration().Tool.Run(ctx, twoTasks); res.Err == nil || !strings.Contains(res.Err.Error(), "exceeds limit 1") {
		t.Fatalf("expected updated maxChildren limit error, got %v", res.Err)
	}
	ctx2 := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{ExecutionID: "exec-d", InvocationID: "call-d2"})
	if res := r.Registration().Tool.Run(withTeamDepth(ctx2, 2), args); res.Err != nil {
		t.Fatalf("expected depth 2 allowed after UpdateConfig(MaxDepth=3), got %v", res.Err)
	}
}
