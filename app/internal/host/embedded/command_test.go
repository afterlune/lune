package embedded_test

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"

	registry "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/tools"
)

type inspectionExecutor struct {
	caps     []string
	requests []tool.CommandRequest
}

func (e *inspectionExecutor) Capabilities() []string { return e.caps }
func (e *inspectionExecutor) Execute(_ context.Context, req tool.CommandRequest) (tool.CommandResult, error) {
	e.requests = append(e.requests, req)
	return tool.CommandResult{Output: "ok", ExitCode: new(0)}, nil
}

type commandVerdict tool.PermissionDecisionKind

func (v commandVerdict) Authorize(context.Context, tool.PermissionEvaluation) (tool.PermissionVerdict, error) {
	return tool.PermissionVerdict{Decision: tool.PermissionDecisionKind(v)}, nil
}

func inspectionRegistry(t *testing.T, e *inspectionExecutor) (*registry.Registry, *tools.Toolset) {
	t.Helper()
	set, err := tools.NewToolset(tools.ToolsetOptions{Workspace: t.TempDir(), CommandExecutor: e})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close(context.Background()) })
	regs, err := registry.HostToolRegistrations(set.Registrations())
	if err != nil {
		t.Fatal(err)
	}
	r, err := registry.NewRegistry(regs...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	r.SetPermissionPolicy(set.PermissionPolicy(nil))
	if err := r.SetPermissionMode(registry.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	return r, set
}

func TestAdvisoryShellApproval(t *testing.T) {
	e := &inspectionExecutor{caps: []string{"sandbox-policy", "advisory-read-only"}}
	r, set := inspectionRegistry(t, e)
	args := json.RawMessage(`{"command":"rg --files"}`)
	ctx := registry.WithSessionApprovalStore(tool.WithPermissionMode(t.Context(), "read-only"), registry.NewSessionApprovalStore(nil))
	if !r.ToolVisible("command") || r.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{Name: "command", Arguments: string(args)}) {
		t.Fatal("advisory shell must be visible and serial")
	}
	durable := registry.WithDurableApproval(ctx, true)
	var pending *registry.ApprovalRequiredError
	if err := r.Run(durable, "command", args).Err; !errors.As(err, &pending) || !strings.Contains(pending.Request.Reason, "may modify workspace") || pending.Request.RequireExplicitConfirmation || len(e.requests) != 0 {
		t.Fatalf("missing review: %v", err)
	}
	reply := registry.PreapprovedRequest{Tool: "command", Arguments: args, Fingerprint: pending.Request.Fingerprint, Decision: registry.ApprovalAllowOnce}
	resumed := registry.WithPreapprovedRequest(durable, reply)
	if err := r.Run(resumed, "command", json.RawMessage(`{"command":"pwd"}`)).Err; !errors.As(err, &pending) {
		t.Fatalf("approval applied to different command: %v", err)
	}
	if err := r.Run(resumed, "command", args).Err; err != nil {
		t.Fatal(err)
	}
	if len(e.requests) != 1 {
		t.Fatalf("executions=%d", len(e.requests))
	}
	p := e.requests[0].Sandbox
	if !p.AdvisoryReadOnly || p.ReadOnlyWorkspace || p.Network || p.PermissionMode != "workspace" || len(p.ProtectedPaths) == 0 {
		t.Fatalf("invalid policy %+v", p)
	}
	r.SetPermissionPolicy(set.PermissionPolicy(commandVerdict(tool.PermissionAllow)))
	if err := r.Run(durable, "command", args).Err; !errors.As(err, &pending) {
		t.Fatalf("custom allow waived review: %v", err)
	}
	r.SetPermissionPolicy(set.PermissionPolicy(nil))
	count := 0
	r.SetPermissionApprovalDecisionHandler(func(context.Context, registry.PermissionRequest) registry.ApprovalDecision {
		count++
		if count == 2 {
			return registry.ApprovalAllowSession
		}
		return registry.ApprovalDeny
	})
	if err := r.Run(ctx, "command", args).Err; err == nil {
		t.Fatal("executed despite denial")
	}
	for range 2 {
		if err := r.Run(ctx, "command", args).Err; err != nil {
			t.Fatal(err)
		}
	}
	if count != 2 || len(e.requests) != 3 {
		t.Fatalf("reviews=%d executions=%d", count, len(e.requests))
	}
	fresh := registry.WithSessionApprovalStore(t.Context(), registry.NewSessionApprovalStore(nil))
	if err := r.Run(fresh, "command", args).Err; err == nil {
		t.Fatal("inherited approval")
	}
	for _, raw := range []string{`{"command":"pwd","background":true}`, `{"command":"pwd","sandbox_permissions":"network","justification":"test"}`, `{"command":"docker volume rm data"}`} {
		if err := r.Run(ctx, "command", json.RawMessage(raw)).Err; err == nil {
			t.Fatal("unsafe command accepted")
		}
	}
	if err := r.Run(tool.WithNoInteractiveDecisions(ctx, true), "command", args).Err; err == nil {
		t.Fatal("noninteractive approval bypass")
	}
	if err := r.Run(tool.WithReadOnlyShell(ctx, true), "command", args).Err; err == nil {
		t.Fatal("weakened explicit OS constraint")
	}
	if count != 3 || len(e.requests) != 3 {
		t.Fatalf("reviews=%d executions=%d", count, len(e.requests))
	}
}

func TestShellRequiresSandboxCapability(t *testing.T) {
	e := &inspectionExecutor{}
	r, _ := inspectionRegistry(t, e)
	args := json.RawMessage(`{"command":"pwd"}`)
	if r.ToolVisible("command") || r.Run(t.Context(), "command", args).Err == nil || len(e.requests) != 0 {
		t.Fatal("unisolated shell exposed")
	}
	if runtime.GOOS == "windows" {
		return
	}
	e.caps = []string{"sandbox-policy"}
	if err := r.Run(t.Context(), "command", args).Err; err != nil {
		t.Fatal(err)
	}
	if len(e.requests) != 1 || !e.requests[0].Sandbox.ReadOnlyWorkspace || e.requests[0].Sandbox.Network || e.requests[0].Sandbox.AdvisoryReadOnly {
		t.Fatal("hard sandbox weakened")
	}
}
