package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type kernelStubTool struct {
	name        string
	desc        string
	run         func(context.Context, json.RawMessage) Result
	prepareAuth func(context.Context, json.RawMessage, string, bool) (publictool.AuthorizationPrep, error)
	streamRead  bool
	owns        func(context.Context, json.RawMessage) bool
}

func (k kernelStubTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:        k.name,
		Description: k.desc,
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":true}`),
	}
}

func (k kernelStubTool) Run(ctx context.Context, args json.RawMessage) Result {
	if k.run != nil {
		return k.run(ctx, args)
	}
	return Result{Output: k.desc}
}

func (k kernelStubTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, mode string, planMode bool) (publictool.AuthorizationPrep, error) {
	if k.prepareAuth != nil {
		return k.prepareAuth(ctx, args, mode, planMode)
	}
	return publictool.AuthorizationPrep{}, nil
}

func (k kernelStubTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}

func (k kernelStubTool) ValidStreamRead(json.RawMessage) bool { return k.streamRead }

func (k kernelStubTool) OwnsCall(ctx context.Context, args json.RawMessage) bool {
	return k.owns != nil && k.owns(ctx, args)
}

func TestKernelRegistryOverrideAndAtomicRestore(t *testing.T) {
	defaultTool := kernelStubTool{name: "echo", desc: "default echo"}
	reg, err := NewRegistry(ToolRegistration{
		Tool: defaultTool,
		Metadata: model.ToolMetadata{
			Category:        model.ToolCategory{Name: "demo", Description: "Demo tools."},
			PermissionClass: model.ToolPermissionWorkspaceRead,
			ReadOnly:        true,
			AlwaysVisible:   true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if err := reg.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}

	if res := reg.Run(context.Background(), "echo", json.RawMessage(`{}`)); res.Err != nil || res.Output != "default echo" {
		t.Fatalf("default run = %#v", res)
	}

	override := kernelStubTool{name: "echo", desc: "override echo"}
	if err := reg.ReplaceGroupWithOverrides("ext", []ToolRegistration{{
		Tool: override,
		Metadata: model.ToolMetadata{
			Category:        model.ToolCategory{Name: "ext", Description: "Ext tools."},
			PermissionClass: model.ToolPermissionNetwork,
		},
	}}); err != nil {
		t.Fatal(err)
	}
	if res := reg.Run(context.Background(), "echo", json.RawMessage(`{}`)); res.Err != nil || res.Output != "override echo" {
		t.Fatalf("override run = %#v", res)
	}
	meta, ok := reg.ToolMetadata("echo")
	if !ok || meta.Category.Name != "demo" || !meta.AlwaysVisible {
		t.Fatalf("override lost built-in metadata: %#v ok=%v", meta, ok)
	}

	if err := reg.ReplaceGroupWithOverrides("ext", nil); err != nil {
		t.Fatal(err)
	}
	if res := reg.Run(context.Background(), "echo", json.RawMessage(`{}`)); res.Err != nil || res.Output != "default echo" {
		t.Fatalf("restored run = %#v", res)
	}
}

func TestKernelRegistryFallbackOwnerAndStreamRead(t *testing.T) {
	defaultTool := kernelStubTool{
		name:       "control",
		desc:       "default control",
		streamRead: true,
		owns: func(_ context.Context, args json.RawMessage) bool {
			return strings.Contains(string(args), "owned-by-default")
		},
	}
	reg, err := NewRegistry(ToolRegistration{
		Tool: defaultTool,
		Metadata: model.ToolMetadata{
			Category:        model.ToolCategory{Name: "demo", Description: "Demo tools."},
			PermissionClass: model.ToolPermissionWorkspaceRead,
			ReadOnly:        true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if err := reg.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}

	if err := reg.ReplaceGroupWithOverrides("ext", []ToolRegistration{{
		Tool: kernelStubTool{name: "control", desc: "override control"},
		Metadata: model.ToolMetadata{
			Category:        model.ToolCategory{Name: "ext", Description: "Ext tools."},
			PermissionClass: model.ToolPermissionWorkspaceRead,
			ReadOnly:        true,
		},
	}}); err != nil {
		t.Fatal(err)
	}
	if res := reg.Run(context.Background(), "control", json.RawMessage(`{"id":"owned-by-default"}`)); res.Err != nil || res.Output != "default control" {
		t.Fatalf("fallback owner run = %#v", res)
	}
	if res := reg.Run(context.Background(), "control", json.RawMessage(`{"id":"new"}`)); res.Err != nil || res.Output != "override control" {
		t.Fatalf("non-owned override run = %#v", res)
	}
	if res := reg.Run(StreamReadContext(context.Background()), "control", json.RawMessage(`{}`)); !errors.Is(res.Err, ErrDeferStreamRead) {
		t.Fatalf("expected ErrDeferStreamRead for non-stream-readable override, got %v", res.Err)
	}
}

func TestKernelInteractiveApprovalChoicesAreSessionScoped(t *testing.T) {
	calls := 0
	reg, err := NewRegistry(ToolRegistration{
		Tool: kernelStubTool{
			name: "write_op",
			desc: "write",
			run: func(context.Context, json.RawMessage) Result {
				calls++
				return Result{Output: "written"}
			},
		},
		Metadata: model.ToolMetadata{
			Category:        model.ToolCategory{Name: "demo", Description: "Demo tools."},
			PermissionClass: model.ToolPermissionCommand,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if err := reg.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	// Trigger approval via AuthorizableTool requiring confirmation.
	decisions := []ApprovalDecision{ApprovalDeny, ApprovalAllowOnce, ApprovalAllowSession}
	idx := 0
	prompts := 0
	reg.SetPermissionApprovalDecisionHandler(func(context.Context, PermissionRequest) ApprovalDecision {
		prompts++
		if idx >= len(decisions) {
			return ApprovalDeny
		}
		d := decisions[idx]
		idx++
		return d
	})

	sessionA := WithSessionApprovalStore(context.Background(), NewSessionApprovalStore(nil))
	if res := reg.Run(sessionA, "write_op", json.RawMessage(`{"a":1}`)); res.Err == nil {
		t.Fatal("deny allowed execution")
	}
	if res := reg.Run(sessionA, "write_op", json.RawMessage(`{"a":1}`)); res.Err != nil {
		t.Fatalf("allow once failed: %v", res.Err)
	}
	if res := reg.Run(sessionA, "write_op", json.RawMessage(`{"a":1}`)); res.Err != nil {
		t.Fatalf("allow session failed: %v", res.Err)
	}
	if res := reg.Run(sessionA, "write_op", json.RawMessage(`{"a":1}`)); res.Err != nil {
		t.Fatalf("remembered session approval failed: %v", res.Err)
	}
	if prompts != 3 || calls != 3 {
		t.Fatalf("sessionA prompts=%d calls=%d, want 3/3", prompts, calls)
	}

	// A new session must NOT inherit sessionA's approval.
	sessionB := WithSessionApprovalStore(context.Background(), NewSessionApprovalStore(nil))
	if res := reg.Run(sessionB, "write_op", json.RawMessage(`{"a":1}`)); res.Err == nil {
		t.Fatal("sessionB inherited sessionA's approval")
	}
	if prompts != 4 || calls != 3 {
		t.Fatalf("sessionB prompts=%d calls=%d, want 4/3", prompts, calls)
	}
}

type staticDenyToApprovalPolicy struct{}

func (staticDenyToApprovalPolicy) Authorize(context.Context, publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	return publictool.PermissionVerdict{Decision: publictool.PermissionRequireApproval}, nil
}

type hostOptionalIfacesTool struct {
	name            string
	streamSafe      bool
	concurrencySafe bool
	pathGrant       *publictool.PathGrant
}

func (t hostOptionalIfacesTool) Definition() publictool.Definition {
	return publictool.Definition{
		Name:        t.name,
		Description: "Host tool with optional interfaces",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}

func (t hostOptionalIfacesTool) Run(context.Context, json.RawMessage) publictool.Result {
	return publictool.Result{Output: "ok"}
}

func (t hostOptionalIfacesTool) PrepareAuthorization(context.Context, json.RawMessage, string, bool) (publictool.AuthorizationPrep, error) {
	return publictool.AuthorizationPrep{PathGrant: t.pathGrant}, nil
}

func (t hostOptionalIfacesTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}

func (t hostOptionalIfacesTool) ValidStreamRead(json.RawMessage) bool { return t.streamSafe }

func (t hostOptionalIfacesTool) IsConcurrencySafe(context.Context, json.RawMessage) bool {
	return t.concurrencySafe
}

type plainReadOnlyHostTool struct{ name string }

func (t plainReadOnlyHostTool) Definition() publictool.Definition {
	return publictool.Definition{
		Name:        t.name,
		Description: "Plain read-only host tool",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}

func (t plainReadOnlyHostTool) Run(context.Context, json.RawMessage) publictool.Result {
	return publictool.Result{Output: "plain"}
}

func TestHostToolAdapterPreservesOptionalInterfaces(t *testing.T) {
	grant := &publictool.PathGrant{Path: t.TempDir(), Access: publictool.PathRead}
	hostRegs, err := HostToolRegistrations([]publictool.Registration{
		{
			Tool: hostOptionalIfacesTool{name: "host_read", streamSafe: true, concurrencySafe: false, pathGrant: grant},
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "files", Description: "Files"},
				PermissionClass: publictool.PermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		},
		{
			Tool: plainReadOnlyHostTool{name: "plain_read"},
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "files", Description: "Files"},
				PermissionClass: publictool.PermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		},
	})
	if err != nil {
		t.Fatalf("HostToolRegistrations: %v", err)
	}
	reg, err := NewRegistry(hostRegs...)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	defer reg.Close()
	if err := reg.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}

	// AuthorizableTool must surface its PathGrant.
	prepared, err := reg.prepareToolAuthorization(context.Background(), "host_read", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("prepareToolAuthorization: %v", err)
	}
	if prepared.pathGrant == nil || prepared.pathGrant.Path != grant.Path || prepared.pathGrant.Access != publictool.PathRead {
		t.Fatalf("pathGrant = %#v, want %#v", prepared.pathGrant, grant)
	}

	// StreamReadableTool must be honored (validStreamRead returns true for host_read, false for plain_read).
	if !validStreamRead(reg.tools["host_read"], reg.toolMetadata["host_read"], json.RawMessage(`{}`)) {
		t.Fatal("expected host_read to satisfy StreamReadableTool")
	}
	if validStreamRead(reg.tools["plain_read"], reg.toolMetadata["plain_read"], json.RawMessage(`{}`)) {
		t.Fatal("expected plain_read not to satisfy StreamReadableTool")
	}

	// ConcurrencySafeTool overrides Metadata.ReadOnly for host_read, while plain_read falls back to ReadOnly.
	if reg.IsConcurrencySafeCall(context.Background(), model.OutputFunctionCall{Name: "host_read", Arguments: `{}`}) {
		t.Fatal("host_read IsConcurrencySafe(false) was ignored")
	}
	if !reg.IsConcurrencySafeCall(context.Background(), model.OutputFunctionCall{Name: "plain_read", Arguments: `{}`}) {
		t.Fatal("plain_read did not fall back to Metadata.ReadOnly=true")
	}
}
