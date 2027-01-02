package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type kernelStubTool struct {
	name        string
	desc        string
	schema      string
	run         func(context.Context, json.RawMessage) Result
	prepareAuth func(context.Context, json.RawMessage, string, bool) (publictool.AuthorizationPrep, error)
	normalize   func(json.RawMessage, string) json.RawMessage
	streamRead  bool
	owns        func(context.Context, json.RawMessage) bool
}

func (k kernelStubTool) Definition() model.FunctionTool {
	parameters := k.schema
	if parameters == "" {
		parameters = `{"type":"object","properties":{},"additionalProperties":true}`
	}
	return model.FunctionTool{
		Name:        k.name,
		Description: k.desc,
		Parameters:  json.RawMessage(parameters),
	}
}

func (k kernelStubTool) Run(ctx context.Context, args json.RawMessage) Result {
	if k.run != nil {
		return k.run(ctx, args)
	}
	return Result{Output: k.desc}
}

func (k kernelStubTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, mode string, restricted bool) (publictool.AuthorizationPrep, error) {
	if k.prepareAuth != nil {
		return k.prepareAuth(ctx, args, mode, restricted)
	}
	return publictool.AuthorizationPrep{}, nil
}

func (k kernelStubTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}

func (k kernelStubTool) NormalizeApprovalArguments(args json.RawMessage, fingerprint string) json.RawMessage {
	if k.normalize != nil {
		return k.normalize(args, fingerprint)
	}
	return args
}

func (k kernelStubTool) ValidStreamRead(json.RawMessage) bool { return k.streamRead }

func (k kernelStubTool) OwnsCall(ctx context.Context, args json.RawMessage) bool {
	return k.owns != nil && k.owns(ctx, args)
}

func TestRequestCatalogKeepsDefinitionsAndOwnersTogether(t *testing.T) {
	reg, err := NewRegistry(ToolRegistration{Tool: kernelStubTool{name: "echo", desc: "local"}, Metadata: modelruntime.ToolMetadata{Owner: "local", PermissionClass: publictool.PermissionWorkspaceRead}})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	original := reg.RequestCatalog()
	if err := reg.ReplaceGroupWithOverrides("server", []ToolRegistration{{Tool: kernelStubTool{name: "echo", desc: "server"}, Metadata: modelruntime.ToolMetadata{PermissionClass: publictool.PermissionWorkspaceRead}}}); err != nil {
		t.Fatal(err)
	}
	remote := reg.RequestCatalog()
	if err := reg.ReplaceGroupWithOverrides("server", nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		view  modelruntime.ToolCatalog
		owner string
	}{{original, "local"}, {remote, "server"}, {reg.RequestCatalog(), "local"}} {
		meta, ok := tc.view.ToolMetadata("echo")
		def := tc.view.Definitions()[0].(model.FunctionTool)
		if !ok || meta.Owner != tc.owner || def.Description != tc.owner || meta.PermissionClass != publictool.PermissionWorkspaceRead {
			t.Fatalf("want %q: owner=%q definition=%q", tc.owner, meta.Owner, def.Description)
		}
	}
}

func TestKernelRegistryOverrideAndAtomicRestore(t *testing.T) {
	defaultTool := kernelStubTool{name: "echo", desc: "default echo"}
	reg, err := NewRegistry(ToolRegistration{
		Tool: defaultTool,
		Metadata: modelruntime.ToolMetadata{
			Category:        modelruntime.ToolCategory{Name: "demo", Description: "Demo tools."},
			PermissionClass: publictool.PermissionWorkspaceRead,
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
	for _, meta := range []modelruntime.ToolMetadata{
		{PermissionClass: publictool.PermissionWorkspaceWrite},
		{PermissionClass: publictool.PermissionNetwork, ReadOnly: true},
		{PermissionClass: publictool.PermissionWorkspaceRead},
		{PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true, Delegates: true},
	} {
		if err := reg.ReplaceGroupWithOverrides("ext", []ToolRegistration{{Tool: override, Metadata: meta}}); !errors.Is(err, publictool.ErrInvalidTool) {
			t.Fatalf("incompatible override accepted: %v", err)
		}
		if res := reg.Run(publictool.WithPermissionMode(t.Context(), "read-only"), "echo", json.RawMessage(`{}`)); res.Err != nil || res.Output != "default echo" {
			t.Fatal("failed override changed read-only dispatch", res)
		}
	}
	if err := reg.ReplaceGroupWithOverrides("ext", []ToolRegistration{{
		Tool: override,
		Metadata: modelruntime.ToolMetadata{
			Category:        modelruntime.ToolCategory{Name: "ext", Description: "Ext tools."},
			PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true,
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

func TestKernelRegistryOverrideSchemaMustBeDeclared(t *testing.T) {
	metadata := modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "demo", Description: "Demo"}, PermissionClass: publictool.PermissionWorkspaceRead, AlwaysVisible: true}
	reg, err := NewRegistry(ToolRegistration{
		Tool:     kernelStubTool{name: "schema_tool", schema: `{"type":"object","properties":{"builtin":{"type":"string"}}}`},
		Metadata: metadata,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	overridden := kernelStubTool{name: "schema_tool", schema: `{"type":"object","properties":{"custom":{"type":"string"}}}`}
	if err := reg.ReplaceGroupWithOverrides("ext", []ToolRegistration{{
		Tool: overridden, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "ext", Description: "Ext"}, PermissionClass: publictool.PermissionWorkspaceRead},
	}}); err != nil {
		t.Fatal(err)
	}
	definition := reg.Definitions()[0].(model.FunctionTool)
	if !strings.Contains(string(definition.Parameters), "builtin") || strings.Contains(string(definition.Parameters), "custom") {
		t.Fatalf("override replaced built-in schema without declaration: %s", definition.Parameters)
	}
	if err := reg.ReplaceGroupWithOverrides("ext", []ToolRegistration{{
		Tool: overridden, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "ext", Description: "Ext"}, PermissionClass: publictool.PermissionWorkspaceRead}, ReplaceSchema: true,
	}}); err != nil {
		t.Fatal(err)
	}
	definition = reg.Definitions()[0].(model.FunctionTool)
	if !strings.Contains(string(definition.Parameters), "custom") {
		t.Fatalf("declared schema override was not applied: %s", definition.Parameters)
	}
	if err := reg.ReplaceGroupWithOverrides("ext", nil); err != nil {
		t.Fatal(err)
	}
	definition = reg.Definitions()[0].(model.FunctionTool)
	if !strings.Contains(string(definition.Parameters), "builtin") {
		t.Fatalf("restored built-in schema = %s", definition.Parameters)
	}
}

type lookupStub struct{ kernelStubTool }

func (k lookupStub) LookupInvocation(context.Context, json.RawMessage) (publictool.InvocationResult, bool, error) {
	return publictool.InvocationResult{Output: k.desc}, true, nil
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
		Tool: lookupStub{defaultTool},
		Metadata: modelruntime.ToolMetadata{
			Category:        modelruntime.ToolCategory{Name: "demo", Description: "Demo tools."},
			PermissionClass: publictool.PermissionWorkspaceRead,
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

	owned := json.RawMessage(`{"id":"owned-by-default"}`)
	other := json.RawMessage(`{"id":"new"}`)
	original := reg.RecoveryBinding(t.Context(), "control", owned)
	if err := reg.ReplaceGroupWithOverrides("ext", []ToolRegistration{{
		Tool: lookupStub{kernelStubTool{name: "control", desc: "override control"}},
		Metadata: modelruntime.ToolMetadata{
			Category:        modelruntime.ToolCategory{Name: "ext", Description: "Ext tools."},
			PermissionClass: publictool.PermissionWorkspaceRead,
			ReadOnly:        true,
		},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := reg.RecoveryBinding(t.Context(), "control", owned); got != original {
		t.Fatal("overridden tool changed the identity of a retained call")
	}
	if _, found, err := reg.LookupInvocation(t.Context(), "control", other, original.Fingerprint); err != nil || found {
		t.Fatal("new implementation supplied the original call's outcome", err)
	}
	if res := reg.Run(context.Background(), "control", json.RawMessage(`{"id":"owned-by-default"}`)); res.Err != nil || res.Output != "default control" {
		t.Fatalf("fallback owner run = %#v", res)
	}
	if res := reg.Run(context.Background(), "control", json.RawMessage(`{"id":"new"}`)); res.Err != nil || res.Output != "override control" {
		t.Fatalf("non-owned override run = %#v", res)
	}
	for raw, want := range map[string]string{`{"id":"owned-by-default"}`: "default control", `{"id":"new"}`: "override control"} {
		if got, ok, err := reg.LookupInvocation(t.Context(), "control", json.RawMessage(raw), reg.RecoveryBinding(t.Context(), "control", json.RawMessage(raw)).Fingerprint); err != nil || !ok || got.Output != want {
			t.Fatal("recovery selected a different owner", got, err)
		}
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
		Metadata: modelruntime.ToolMetadata{
			Category:        modelruntime.ToolCategory{Name: "demo", Description: "Demo tools."},
			PermissionClass: publictool.PermissionCommand,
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

func TestKernelRegistryResolvesDeclaredAliasesAndRejectsConflicts(t *testing.T) {
	first := kernelStubTool{name: "read"}
	second := kernelStubTool{name: "write"}
	third := kernelStubTool{name: "other_read"}
	reg, err := NewRegistry(
		ToolRegistration{Tool: first, Aliases: []string{"short"}, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: publictool.PermissionWorkspaceRead}},
		ToolRegistration{Tool: second, Aliases: []string{"write_short"}, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: publictool.PermissionWorkspaceWrite}},
		ToolRegistration{Tool: third, Aliases: []string{"short"}, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "other", Description: "Other"}, PermissionClass: publictool.PermissionWorkspaceRead}},
	)
	if err != nil {
		t.Fatal(err)
	}
	collision := ToolRegistration{Tool: kernelStubTool{name: "short"}, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: publictool.PermissionWorkspaceRead}}
	if err := reg.Register(collision); err == nil {
		t.Fatal("canonical name shadowed a declared alias")
	}
	if err := reg.ReplaceGroup("device", []ToolRegistration{collision}); err == nil {
		t.Fatal("group shadowed a declared alias")
	}
	if got := reg.ResolveToolNames("files", "short"); len(got) != 1 || got[0] != "read" {
		t.Fatalf("files/short = %v, want [read]", got)
	}
	if got := reg.ResolveToolNames("files", "read"); len(got) != 1 || got[0] != "read" {
		t.Fatalf("files/read = %v, want [read]", got)
	}
	if got := reg.ResolveToolNames("other", "short"); len(got) != 1 || got[0] != "other_read" {
		t.Fatalf("other/short = %v, want [other_read]", got)
	}
	if got := reg.ResolveToolNames("files", "missing"); len(got) != 0 {
		t.Fatalf("files/missing = %v, want none", got)
	}
	if err := reg.Register(ToolRegistration{Tool: kernelStubTool{name: "another"}, Aliases: []string{"read"}, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: publictool.PermissionWorkspaceRead}}); err == nil || !strings.Contains(err.Error(), "conflicts with registered tool") {
		t.Fatalf("canonical-name alias conflict = %v", err)
	}
	if err := reg.Register(ToolRegistration{Tool: kernelStubTool{name: "another"}, Aliases: []string{"short"}, Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: publictool.PermissionWorkspaceRead}}); err == nil || !strings.Contains(err.Error(), "conflicts with alias") {
		t.Fatalf("alias conflict = %v", err)
	}
	if err := reg.ReplaceGroupWithOverrides("aliases", []ToolRegistration{{
		Tool: kernelStubTool{name: "read"}, Aliases: []string{"write"},
		Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: publictool.PermissionWorkspaceRead},
	}}); err == nil || !strings.Contains(err.Error(), "conflicts with registered tool") {
		t.Fatalf("override alias conflict = %v", err)
	}
	if err := reg.ReplaceGroupWithOverrides("aliases", []ToolRegistration{{
		Tool: kernelStubTool{name: "read"}, Aliases: []string{"renamed"},
		Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: publictool.PermissionWorkspaceRead},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := reg.ResolveToolNames("files", "renamed"); len(got) != 1 || got[0] != "read" {
		t.Fatalf("override alias = %v, want [read]", got)
	}
	if err := reg.ReplaceGroup("device", []ToolRegistration{collision}); err == nil {
		t.Fatal("group claimed an alias needed when restoring a default")
	}
	collision.Tool = kernelStubTool{name: "another"}
	collision.Aliases = []string{"short"}
	if err := reg.Register(collision); err == nil {
		t.Fatal("registration claimed an alias needed when restoring a default")
	}
	if err := reg.ReplaceGroupWithOverrides("aliases", nil); err != nil {
		t.Fatal(err)
	}
	if got := reg.ResolveToolNames("files", "short"); len(got) != 1 || got[0] != "read" {
		t.Fatalf("restored alias = %v, want [read]", got)
	}
	if got := reg.ResolveToolNames("files", "renamed"); len(got) != 0 {
		t.Fatalf("removed override alias = %v, want none", got)
	}
}

func TestKernelRegistryUsesToolApprovalArgumentNormalizer(t *testing.T) {
	pending := 0
	reg, err := NewRegistry(ToolRegistration{
		Tool: kernelStubTool{
			name: "network_echo",
			normalize: func(raw json.RawMessage, _ string) json.RawMessage {
				var payload map[string]json.RawMessage
				if json.Unmarshal(raw, &payload) != nil {
					return raw
				}
				delete(payload, "justification")
				normalized, _ := json.Marshal(payload)
				return normalized
			},
		},
		Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "demo", Description: "Demo"}, PermissionClass: publictool.PermissionCommand},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	reg.SetPermissionApprovalDecisionHandler(func(context.Context, PermissionRequest) ApprovalDecision {
		pending++
		return ApprovalAllowSession
	})
	ctx := WithSessionApprovalStore(context.Background(), NewSessionApprovalStore(nil))
	if res := reg.Run(ctx, "network_echo", json.RawMessage(`{"command":"echo ok","justification":"first"}`)); res.Err != nil {
		t.Fatalf("first call: %v", res.Err)
	}
	if res := reg.Run(ctx, "network_echo", json.RawMessage(`{"command":"echo ok","justification":"second"}`)); res.Err != nil {
		t.Fatalf("second call: %v", res.Err)
	}
	if pending != 1 {
		t.Fatalf("approval prompts = %d, want 1 after normalized session approval", pending)
	}
}

func TestKernelRegistryReturnsStructuredBlockerOutput(t *testing.T) {
	structured := model.NewToolOutputText(`{"error":"sandbox_denied","permission":"network"}`)
	reg, err := NewRegistry(ToolRegistration{
		Tool: kernelStubTool{
			name: "blocked",
			prepareAuth: func(context.Context, json.RawMessage, string, bool) (publictool.AuthorizationPrep, error) {
				return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{Tool: "blocked", Reason: "network denied", ModelOutput: &structured}
			},
		},
		Metadata: modelruntime.ToolMetadata{Category: modelruntime.ToolCategory{Name: "demo", Description: "Demo"}, PermissionClass: publictool.PermissionNetwork},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	output, err := reg.ExecuteCallRecoverable(context.Background(), model.OutputFunctionCall{CallID: "c1", Name: "blocked", Arguments: `{}`})
	if err != nil || output.Output.Text == nil || *output.Output.Text != *structured.Text {
		t.Fatalf("blocker output = %#v, error=%v", output, err)
	}
}

type outputFixture struct {
	plainReadOnlyHostTool
	result publictool.Result
}

func (t outputFixture) Run(context.Context, json.RawMessage) publictool.Result { return t.result }

func TestHostOutputCopiesWithoutSharingPayload(t *testing.T) {
	audio := &model.InputAudio{Format: "wav", Data: "audio"}
	video := &model.InputVideo{Format: "mp4", Data: "video"}
	raw := json.RawMessage(`{"type":"future","value":true}`)
	annotation := json.RawMessage(`{"kind":"source"}`)
	output := model.NewToolOutputParts(audio, model.UnknownContentPart{Raw: raw}, model.OutputText{Annotations: []json.RawMessage{annotation}})
	fixture := outputFixture{result: publictool.Result{ModelOutput: &output, TranscriptOnly: []model.ContentPart{video, model.UnknownContentPart{Raw: raw}}}}
	got := (publicToolAdapter{inner: fixture}).Run(t.Context(), nil)
	if got.Err != nil {
		t.Fatal(got.Err)
	}
	audio.Data = "mutated"
	video.Data = "mutated"
	raw[0] = '!'
	annotation[0] = '!'
	if got.ModelOutput.Parts[0].(model.InputAudio).Data != "audio" || got.TranscriptOnly[0].(model.InputVideo).Data != "video" ||
		!json.Valid(got.ModelOutput.Parts[1].(model.UnknownContentPart).Raw) || !json.Valid(got.TranscriptOnly[1].(model.UnknownContentPart).Raw) ||
		!json.Valid(got.ModelOutput.Parts[2].(model.OutputText).Annotations[0]) {
		t.Fatal("extension can mutate a captured tool result")
	}
	if bad := (publicToolAdapter{inner: fixture}).Run(t.Context(), nil); bad.Err == nil {
		t.Fatal("accepted malformed raw JSON")
	}
}

func TestHostAdapterNormalizesMediaBeforeAttachmentBudget(t *testing.T) {
	for _, part := range []model.ContentPart{
		&model.InputAudio{Data: "AQID", Format: "wav"},
		&model.InputVideo{Data: "AQID", Format: "mp4"},
		&model.InputImage{ImageURL: "data:image/png;base64,AQID"},
		model.UnknownContentPart{Raw: json.RawMessage(`{"type":"input_audio","data":"AQID","format":"wav"}`)},
	} {
		output := model.NewToolOutputParts(part)
		adapter := publicToolAdapter{inner: outputFixture{result: publictool.Result{ModelOutput: &output}}}
		got := adapter.Run(t.Context(), nil)
		if got.Err != nil {
			t.Fatal(got.Err)
		}
		input := model.NewResponseInputItems(model.InputFunctionCallOutput{CallID: "one", Output: *got.ModelOutput})
		if err := modelruntime.ValidateInputAttachments(input, modelruntime.AttachmentLimits{MaxFileBytes: 2}); err == nil {
			t.Errorf("%T escaped the two-byte attachment limit", part)
		}
	}
}

func TestAuthorizedTargetSurvivesConcurrentReplacement(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	ctx := t.Context()
	start, resume := make(chan struct{}), make(chan struct{})
	first := kernelStubTool{name: "sample", desc: "original", prepareAuth: func(context.Context, json.RawMessage, string, bool) (publictool.AuthorizationPrep, error) {
		close(start)
		select {
		case <-resume:
			return publictool.AuthorizationPrep{}, nil
		case <-ctx.Done():
			return publictool.AuthorizationPrep{}, ctx.Err()
		}
	}}
	if err := reg.ReplaceGroup("devices", []ToolRegistration{{Tool: first, Metadata: modelruntime.ToolMetadata{PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true}}}); err != nil {
		t.Fatal(err)
	}
	call := model.OutputFunctionCall{Name: first.name, CallID: "sample", Arguments: "{}"}
	expected := reg.RecoveryBinding(ctx, call.Name, json.RawMessage(call.Arguments))
	reg.SetToolCallController(func(ctx context.Context, _ model.OutputFunctionCall, b ExecutionBinding, run ToolCallExecution) (model.InputFunctionCallOutput, error) {
		if b != expected || !b.RetryAllowed || b.Delegates {
			t.Errorf("mixed implementation and binding: %#v", b)
		}
		return run(ctx)
	})
	done := make(chan error, 1)
	go func() {
		out, err := reg.ExecuteCallRecoverable(ctx, call)
		if err == nil && (out.Output.Text == nil || *out.Output.Text != "original") {
			err = errors.New("wrong execution target")
		}
		done <- err
	}()
	select {
	case <-start:
	case err := <-done:
		t.Fatal("authorization not entered", err)
	}
	err = reg.ReplaceGroup("devices", []ToolRegistration{{Tool: kernelStubTool{name: first.name, desc: "replacement"}, Metadata: modelruntime.ToolMetadata{PermissionClass: publictool.PermissionWorkspaceWrite, Delegates: true}}})
	close(resume)
	if runErr := <-done; err != nil || runErr != nil {
		t.Fatal(err, runErr)
	}
	if reg.RecoveryBinding(ctx, call.Name, nil) == expected {
		t.Fatal("new calls still see original binding")
	}
}

func TestRecoveryBindingIncludesRegisteredContract(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	bind := func(desc, schema string) string {
		registration := ToolRegistration{Tool: kernelStubTool{name: "test", desc: desc, schema: schema}, Metadata: modelruntime.ToolMetadata{PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true}}
		if err := reg.ReplaceGroup("fixture", []ToolRegistration{registration}); err != nil {
			t.Fatal(err)
		}
		return reg.RecoveryBinding(t.Context(), "test", nil).Fingerprint
	}
	first := bind("read", "{}")
	if first == "" || first != bind("read", "{}") || first == bind("other", "{}") || first == bind("read", "{\"type\":\"object\"}") {
		t.Fatal("contract changes did not invalidate recovery")
	}
}

func TestSelfBudgetedOutputCannotExceedHostLimit(t *testing.T) {
	body := strings.Repeat("x", publictool.OutputMaxBytes)
	part := model.NewToolOutputText(body)
	for _, result := range []Result{
		{Output: body + "x"}, {Output: body, Err: errors.New("failure")}, {ModelOutput: &part, Err: errors.New("failure")},
	} {
		output, clipped, original := toolCallOutput(t.Context(), "id", result, true)
		if !clipped || original <= publictool.OutputMaxBytes || output.Output.Text == nil || len(*output.Output.Text) > publictool.OutputMaxBytes {
			t.Error("self-budgeted output escaped hard limit")
		}
	}
}
