package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	registry "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/tool"
)

const (
	inspectScope tool.PermissionClass = "scope.inspect"
	triggerScope tool.PermissionClass = "scope.trigger"
)

type instrumentQuery struct{ *countedHostTool }

func (instrumentQuery) ValidStreamRead(json.RawMessage) bool { return true }

type scopeProfiles struct {
	permissions.Default
	classes []permissions.Class
	allow   bool
}

func (p scopeProfiles) PermissionClasses() []permissions.Class { return p.classes }
func (scopeProfiles) Fingerprint() string                      { return "scope-v1" }
func (p scopeProfiles) Authorize(_ context.Context, e tool.PermissionEvaluation) (tool.PermissionVerdict, error) {
	decision := e.DefaultDecision
	if p.allow && (e.Metadata.PermissionClass == inspectScope || e.Metadata.PermissionClass == triggerScope) {
		decision = tool.PermissionAllow
	}
	return tool.PermissionVerdict{Decision: decision}, nil
}

func scopeClasses() []permissions.Class {
	return []permissions.Class{{Name: inspectScope, ReadOnly: true}, {Name: triggerScope}}
}

func TestDeviceClassRegistration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classes []permissions.Class
	}{
		{"undeclared", nil},
		{"built-in", append(scopeClasses(), permissions.Class{Name: tool.PermissionCommand})},
		{"duplicate", append(scopeClasses(), permissions.Class{Name: triggerScope})},
		{"empty", append(scopeClasses(), permissions.Class{})},
		{"padded", append(scopeClasses(), permissions.Class{Name: " scope.inspect"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
			cfg.PermissionProvider = scopeProfiles{classes: tc.classes}
			cfg.Tools = []tool.Registration{(&countedHostTool{name: "capture", permissionClass: triggerScope}).registration()}
			if c, err := newTestCore(cfg); err == nil {
				defer c.Close(t.Context())
				t.Fatal("accepted invalid device registration")
			}
		})
	}
}

func TestDevicePermissions(t *testing.T) {
	ctx := t.Context()
	classes := scopeClasses()
	query := &countedHostTool{name: "query", permissionClass: inspectScope}
	capture := &countedHostTool{name: "capture", permissionClass: triggerScope}
	read := query.registration()
	read.Tool = instrumentQuery{query}
	read.Metadata.ReadOnly = true
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
	cfg.Tools = []tool.Registration{read, capture.registration()}
	if c, err := newTestCore(cfg); !errors.Is(err, tool.ErrInvalidTool) {
		if c != nil {
			c.Close(ctx)
		}
		t.Fatalf("default provider accepted an unknown class: %v", err)
	}
	cfg.PermissionProvider = scopeProfiles{classes: classes, allow: true}
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	// The provider cannot grow the declaration set or lift ceilings after binding.
	classes[1] = permissions.Class{Name: "undeclared", ReadOnly: true}
	if !c.registry.ToolVisibleForMode("query", "read-only") || c.registry.ToolVisibleForMode("capture", "read-only") {
		t.Fatal("visibility does not match read-only ceiling")
	}
	ro := tool.WithPermissionMode(ctx, "read-only")
	// Even a device that opts in to speculative execution is not a file read.
	if res := c.registry.Run(registry.StreamReadContext(ro), "query", []byte("{}")); !errors.Is(res.Err, registry.ErrDeferStreamRead) || query.calls.Load() != 0 {
		t.Fatal("speculative device call ran", res.Err)
	}

	if res := c.registry.Run(ro, "query", []byte("{}")); res.Err != nil || query.calls.Load() != 1 {
		t.Fatal("query", res.Err)
	}
	if res := c.registry.Run(ro, "capture", []byte("{}")); res.Err == nil || capture.calls.Load() != 0 {
		t.Fatal("policy bypassed read-only ceiling")
	}
	if res := c.registry.Run(tool.WithPermissionMode(ctx, "workspace"), "capture", []byte("{}")); res.Err != nil || capture.calls.Load() != 1 {
		t.Fatal("capture", res.Err)
	}
	if c.registry.RecoveryBinding(ctx, "capture", nil).RetryAllowed {
		t.Fatal("capture may trigger hardware twice")
	}
	if c.registry.CanExecuteWithoutApproval(ctx, model.OutputFunctionCall{Name: "query", Arguments: "{}"}) {
		t.Fatal("preflight bypassed provider")
	}
	unmarked := &countedHostTool{name: "next_sample", permissionClass: inspectScope}
	if err := c.ReplaceToolGroup("buffer", []tool.Registration{unmarked.registration()}); err != nil {
		t.Fatal(err)
	}
	if c.registry.ToolVisibleForMode(unmarked.name, "read-only") || c.registry.RecoveryBinding(ctx, unmarked.name, nil).RetryAllowed {
		t.Fatal("class declaration trusted without a read-only tool")
	}
	if res := c.registry.Run(ro, unmarked.name, nil); res.Err == nil || unmarked.calls.Load() != 0 {
		t.Fatal("non-read-only device operation ran")
	}
	extra := &countedHostTool{name: "calibrate", permissionClass: triggerScope}
	if err := c.ReplaceToolGroup("instrument", []tool.Registration{extra.registration()}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []tool.Registration{
		(&countedHostTool{name: "unknown", permissionClass: "undeclared"}).registration(),
		{Tool: extra, Metadata: tool.Metadata{Category: read.Metadata.Category, PermissionClass: triggerScope, ReadOnly: true}},
	} {
		if err := c.ReplaceToolGroup("instrument", []tool.Registration{bad}); !errors.Is(err, tool.ErrInvalidTool) {
			t.Fatalf("invalid update: %v", err)
		}
		if meta, ok := c.registry.ToolMetadata("calibrate"); !ok || meta.Owner != "instrument" {
			t.Fatal("failed registration removed prior tool or owner")
		}
	}
	replacement := &countedHostTool{name: "query", permissionClass: triggerScope}
	if err := c.ReplaceToolGroupWithOverrides("instrument", []tool.Registration{replacement.registration()}); !errors.Is(err, tool.ErrInvalidTool) {
		t.Fatalf("unsafe override: %v", err)
	}
	if res := c.registry.Run(ro, "query", []byte("{}")); res.Err != nil || query.calls.Load() != 2 || replacement.calls.Load() != 0 {
		t.Fatal("override replaced read-only operation")
	}
}

func TestDeviceApprovalRecovery(t *testing.T) {
	for _, tc := range []struct {
		name               string
		before, after      tool.PermissionClass
		delegate, override bool
	}{
		{"device class", triggerScope, inspectScope, false, false},
		{"built-in class", tool.PermissionCommand, tool.PermissionNetwork, false, false},
		{"delegation", triggerScope, triggerScope, true, false},
		{"override owner", triggerScope, triggerScope, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			capture := &countedHostTool{name: "capture", permissionClass: tc.before}
			cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{responses: []*model.ModelResponse{
				hostToolCallResponse("sample", "capture", "{}"), hostTextResponse("observed"),
			}})
			if !tc.before.Builtin() {
				cfg.PermissionProvider = scopeProfiles{classes: scopeClasses()}
			}
			cfg.Tools = []tool.Registration{capture.registration()}
			open := func(reg tool.Registration, owner string) *Core {
				active := cfg
				if !tc.override {
					active.Tools = []tool.Registration{reg}
				}
				c, err := newTestCore(active)
				if err != nil {
					t.Fatal(err)
				}
				if tc.override {
					reg.Owner = owner
					if err := c.ReplaceToolGroupWithOverrides("lab", []tool.Registration{reg}); err != nil {
						t.Fatal(err)
					}
				}
				return c
			}
			c := open(capture.registration(), "sensor-A")
			saved, err := c.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err != nil {
				t.Fatal(err)
			}
			rt, err := c.OpenSessionRuntime(ctx, saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "capture"), PermissionMode: PermissionWorkspace}, StartIfIdle)
			if err != nil {
				t.Fatal(err)
			}
			approval := waitForApprovalRequest(t, rt, nil)
			for {
				view, err := rt.ControlView(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if view.State.Task.Status == TaskPaused && !c.IsSessionRunning(saved.ID) {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(time.Millisecond):
				}
			}
			if capture.calls.Load() != 0 || approval.Tool != "capture" {
				t.Fatal("dispatched before approval")
			}
			id := approval.ID
			if err := rt.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			// A different device operation can have the same model-visible name
			// and arguments. Its predecessor's approval must remain pending.
			changedTool := &countedHostTool{name: "capture", permissionClass: tc.after}
			changed := changedTool.registration()
			changed.Metadata.ReadOnly = tc.after == inspectScope
			changed.Metadata.Delegates = tc.delegate
			other := open(changed, "sensor-B")
			otherRT, err := other.OpenSessionRuntime(ctx, saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := otherRT.ResolveApprovalDecision(ctx, id, tool.ApprovalAllowSession); err == nil {
				t.Fatal("reclassified tool inherited an unrelated approval")
			}
			if err := otherRT.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if err := other.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if changedTool.calls.Load() != 0 {
				t.Fatal("reclassified tool ran")
			}
			c = open(capture.registration(), "sensor-A")
			defer c.Close(context.Background())
			rt, err = c.OpenSessionRuntime(ctx, saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close(context.Background())
			if err := rt.ResolveApprovalWithPermissionLimit(ctx, id, tool.ApprovalAllowSession, PermissionReadOnly); err == nil {
				t.Fatal("weaker client accepted device write")
			}
			saved, err = c.GetSession(ctx, saved.ID)
			if err != nil || len(saved.Approvals) != 0 || capture.calls.Load() != 0 {
				t.Fatal("rejected decision changed device or grants", err)
			}
			if err := rt.ResolveApprovalDecision(ctx, id, tool.ApprovalAllowOnce); err != nil {
				t.Fatal(err)
			}
			if res, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || res.Status != TaskCompleted || capture.calls.Load() != 1 {
				t.Fatal(res.Status, err, capture.calls.Load())
			}
		})
	}
}

type uncertainDevice struct{ *countedHostTool }

func (d uncertainDevice) Run(context.Context, json.RawMessage) tool.Result {
	d.calls.Add(1)
	return tool.Result{Err: tool.ErrOutcomeUnknown}
}

func TestDeviceRecoveryBindsOriginalTarget(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		readOnly, acceptRetry, preflight bool
	}{
		{"write replaced by read", false, false, false},
		{"different reader before decision", true, false, false},
		{"different reader before authorization", true, true, true},
		{"different reader before dispatch", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
			cfg.PermissionProvider = scopeProfiles{classes: scopeClasses(), allow: true}
			c, err := newTestCore(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close(context.Background())
			s, err := c.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			install := func(owner string, read bool) *countedHostTool {
				d := &countedHostTool{name: "capture", permissionClass: triggerScope}
				if read {
					d.permissionClass = inspectScope
				}
				reg := d.registration()
				reg.Owner, reg.Metadata.ReadOnly, reg.Tool = owner, read, uncertainDevice{d}
				if err := c.ReplaceToolGroup("lab", []tool.Registration{reg}); err != nil {
					t.Fatal(err)
				}
				return d
			}
			a := install("A", tc.readOnly)
			id := tool.CallIdentity{SessionID: s.ID, RunID: c.checkpoints.CheckpointID(s.ID), ExecutionID: "execution", InvocationID: "invocation", AgentID: "lead"}
			ctx = tool.WithCallIdentity(tool.WithPermissionMode(model.WithAgentID(ctx, "lead"), "workspace"), id)
			call := model.OutputFunctionCall{CallID: "sample", Name: a.name, Arguments: "{}"}
			var pending *ToolRecoveryRequiredError
			if _, err := c.registry.ExecuteCallRecoverable(ctx, call); !errors.As(err, &pending) || a.calls.Load() != 1 {
				t.Fatal("expected unknown outcome", err)
			}
			retry := func() error {
				return c.resolveToolRecovery(ctx, s.ID, id.InvocationID, ToolRecoveryResolution{Decision: ToolRecoveryRetry})
			}
			if tc.acceptRetry {
				if err := retry(); err != nil {
					t.Fatal(err)
				}
			}
			b := install("B", true)
			switch {
			case !tc.acceptRetry:
				err = retry()
			case tc.preflight:
				_, _, err = c.settledOutput(ctx, call)
			default:
				_, err = c.registry.ExecuteCallRecoverable(ctx, call)
			}
			if !errors.Is(err, ErrToolRecoveryRetryNotAllowed) || a.calls.Load() != 1 || b.calls.Load() != 0 {
				t.Fatal("retry reached a different device", err)
			}
			requests, err := c.executionRecoveries(ctx, s.ID, id.ExecutionID, "", false)
			if err != nil || len(requests) != 1 || requests[0].RetryAllowed {
				t.Fatal("unsafe retry offered", err)
			}
			if err := c.resolveToolRecovery(ctx, s.ID, id.InvocationID, ToolRecoveryResolution{Decision: ToolRecoveryResolve, Output: "verified"}); err != nil {
				t.Fatal(err)
			}
			if _, found, err := c.settledOutput(ctx, call); err != nil || !found || b.calls.Load() != 0 {
				t.Fatal("manual resolution lost", err)
			}
		})
	}
}
