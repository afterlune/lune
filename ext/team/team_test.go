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
