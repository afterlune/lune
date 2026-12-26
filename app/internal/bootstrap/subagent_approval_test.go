package bootstrap

import (
	"context"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type otherService struct{ *planRuntimeProvider }

func (s otherService) Name() string { return "other" }

func TestCrossServiceApprovalWithCeiling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	project, _ := testProjectWithProvider()
	project.Models.Providers["other"] = model.ProviderConfig{Protocol: "responses", BaseURL: "https://example.invalid"}
	project.Models.Profiles["other"] = model.ModelProfile{Provider: "other", Model: "fixture"}
	p := &planRuntimeProvider{responses: []*model.ModelResponse{
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "a", Name: "subagent", Arguments: `{"task":"test","model":"other"}`}}},
		completedText("parent done")}}
	child := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("child done")}}
	rt, e := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": p, "other": otherService{child}}}, SubagentOptions: &subagent.Config{}})
	if e != nil {
		t.Fatal(e)
	}
	defer rt.Shutdown(context.Background())
	s := mustCreatePlanSession(t, rt)
	sr, e := rt.OpenSessionRuntime(ctx, s)
	if e != nil {
		t.Fatal(e)
	}
	defer sr.Close(context.Background())
	text, _ := core.NewTaskInput("demo")
	sub, e := sr.SubmitTurn(ctx, core.TurnRequest{Input: text, PermissionMode: core.PermissionWorkspace}, core.StartIfIdle)
	if e != nil {
		t.Fatal(e)
	}
	for {
		state, e := sr.State(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if len(state.Queue) == 1 && state.Queue[0].Status == "paused" {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err(), len(p.snapshotRequests()))
		}
		time.Sleep(time.Millisecond * 4)
	}
	pending, e := sr.PendingRequests(ctx)
	if e != nil || len(pending) != 1 || pending[0].Approval == nil {
		t.Fatal(e, pending)
	}
	a := pending[0].Approval
	if a.Tool != "subagent" || !a.RequireExplicitConfirmation || len(child.snapshotRequests()) != 0 {
		t.Fatal("missing cross-service confirmation")
	}
	if e = sr.ResolveApprovalWithPermissionLimit(ctx, a.ID, tool.ApprovalAllowOnce, core.PermissionWorkspace); e != nil {
		t.Fatalf("cannot approve with identical ceiling: %v", e)
	}
	if res, e := sr.WaitTurn(ctx, sub.ExecutionID); e != nil || res.Status != core.TaskCompleted || len(child.snapshotRequests()) != 1 {
		t.Fatal(res.Status, e)
	}
}
