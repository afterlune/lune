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

type permissionTestTool struct {
	name  string
	calls int
}

func (t *permissionTestTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (t *permissionTestTool) Run(context.Context, json.RawMessage) Result {
	t.calls++
	return Result{Output: "ran"}
}

func TestPermissionModesAuthorizeToolsAsDesigned(t *testing.T) {
	metadata := map[string]model.ToolMetadata{
		"read_file":   {PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		"write_file":  {PermissionClass: model.ToolPermissionWorkspaceWrite},
		"command":     {PermissionClass: model.ToolPermissionCommand},
		"web_fetch":   {PermissionClass: model.ToolPermissionNetwork, ReadOnly: true},
		"custom_tool": {},
	}
	tests := []struct {
		name          string
		mode          PermissionMode
		allowed       map[string]bool
		needsApproval map[string]bool
	}{
		{
			name:          "read-only",
			mode:          PermissionModeReadOnly,
			allowed:       map[string]bool{"read_file": true, "custom_tool": true},
			needsApproval: map[string]bool{"custom_tool": true},
		},
		{
			name:          "workspace",
			mode:          PermissionModeWorkspace,
			allowed:       map[string]bool{"read_file": true, "write_file": true, "command": true, "web_fetch": true, "custom_tool": true},
			needsApproval: map[string]bool{"command": true, "web_fetch": true, "custom_tool": true},
		},
		{
			name:          "auto",
			mode:          PermissionModeAuto,
			allowed:       map[string]bool{"read_file": true, "write_file": true, "command": true, "web_fetch": true, "custom_tool": true},
			needsApproval: map[string]bool{"command": true, "web_fetch": true, "custom_tool": true},
		},
		{
			name:    "full-access",
			mode:    PermissionModeFullAccess,
			allowed: map[string]bool{"read_file": true, "write_file": true, "command": true, "web_fetch": true, "custom_tool": true},
		},
	}

	toolNames := []string{"read_file", "write_file", "command", "web_fetch", "custom_tool"}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tools := make(map[string]*permissionTestTool, len(toolNames))
			registrations := make([]ToolRegistration, 0, len(toolNames))
			for _, name := range toolNames {
				registeredTool := &permissionTestTool{name: name}
				tools[name] = registeredTool
				registrations = append(registrations, ToolRegistration{Tool: registeredTool, Metadata: metadata[name]})
			}
			registry, err := NewRegistry(registrations...)
			if err != nil {
				t.Fatal(err)
			}
			if err := registry.SetPermissionMode(test.mode); err != nil {
				t.Fatal(err)
			}
			approvals := make(map[string]int)
			registry.SetPermissionApprovalHandler(func(_ context.Context, request PermissionRequest) bool {
				approvals[request.Tool]++
				return true
			})

			for _, name := range toolNames {
				if visible := registry.ToolVisible(name); visible != test.allowed[name] {
					t.Errorf("%s visible = %v, want %v for %s mode", name, visible, test.allowed[name], test.name)
				}
				result := registry.Run(context.Background(), name, json.RawMessage(`{}`))
				wantAllowed := test.allowed[name]
				if wantAllowed && result.Err != nil {
					t.Errorf("%s was rejected: %v", name, result.Err)
				}
				if !wantAllowed && result.Err == nil {
					t.Errorf("%s was allowed", name)
				}
				wantCalls := 0
				if wantAllowed {
					wantCalls = 1
				}
				if tools[name].calls != wantCalls {
					t.Errorf("%s calls = %d, want %d", name, tools[name].calls, wantCalls)
				}
				wantApprovals := 0
				if test.needsApproval[name] {
					wantApprovals = 1
				}
				if approvals[name] != wantApprovals {
					t.Errorf("%s approvals = %d, want %d", name, approvals[name], wantApprovals)
				}
			}
		})
	}
}

func TestPermissionChangeIsRecheckedBeforeExecution(t *testing.T) {
	registeredTool := &permissionTestTool{name: "write_file"}
	registry, err := NewRegistry(ToolRegistration{
		Tool:     registeredTool,
		Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	if !registry.ToolVisible("write_file") {
		t.Fatal("workspace mode hid workspace writes")
	}
	if err := registry.SetPermissionMode(PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if registry.ToolVisible("write_file") {
		t.Fatal("read-only mode exposed workspace writes")
	}
	if result := registry.Run(context.Background(), "write_file", json.RawMessage(`{}`)); result.Err == nil {
		t.Fatal("write succeeded after switching to read-only mode")
	}
	if registeredTool.calls != 0 {
		t.Fatalf("write tool ran %d times after permission change", registeredTool.calls)
	}
}

func TestTaskPermissionOverrideIsScopedToOneCall(t *testing.T) {
	registeredTool := &permissionTestTool{name: "write_file"}
	registry, err := NewRegistry(ToolRegistration{
		Tool:     registeredTool,
		Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if registry.ToolVisible("write_file") || registry.ToolVisibleForMode("write_file", "read-only") {
		t.Fatal("read-only mode exposed a workspace write")
	}
	if !registry.ToolVisibleForMode("write_file", "workspace") {
		t.Fatal("workspace override hid a workspace write")
	}
	ctx := WithPermissionMode(context.Background(), "workspace")
	if result := registry.Run(ctx, "write_file", json.RawMessage(`{}`)); result.Err != nil {
		t.Fatalf("scoped workspace call failed: %v", result.Err)
	}
	if registry.PermissionMode() != PermissionModeReadOnly || registry.ToolVisible("write_file") {
		t.Fatalf("task override changed global permission mode to %q", registry.PermissionMode())
	}
	if result := registry.Run(context.Background(), "write_file", json.RawMessage(`{}`)); result.Err == nil {
		t.Fatal("workspace write succeeded without the scoped override")
	}
	if registeredTool.calls != 1 {
		t.Fatalf("write tool ran %d times, want exactly once", registeredTool.calls)
	}
}

func TestUnclassifiedToolRequestsApprovalInWorkspaceAndReadOnlyModes(t *testing.T) {
	for _, mode := range []PermissionMode{PermissionModeWorkspace, PermissionModeReadOnly} {
		t.Run(string(mode), func(t *testing.T) {
			registeredTool := &permissionTestTool{name: "custom_tool"}
			registry, err := NewRegistry(ToolRegistration{Tool: registeredTool})
			if err != nil {
				t.Fatal(err)
			}
			if err := registry.SetPermissionMode(mode); err != nil {
				t.Fatal(err)
			}
			approvals := 0
			registry.SetPermissionApprovalHandler(func(context.Context, PermissionRequest) bool {
				approvals++
				return true
			})

			result := registry.Run(context.Background(), "custom_tool", json.RawMessage(`{}`))
			if result.Err != nil {
				t.Fatalf("error = %v, want successful approved execution", result.Err)
			}
			if approvals != 1 || registeredTool.calls != 1 {
				t.Fatalf("approvals = %d, calls = %d, want both 1", approvals, registeredTool.calls)
			}
		})
	}
}

func TestAutoModeDenialAndMissingApprovalHandlerBlockTool(t *testing.T) {
	for _, test := range []struct {
		name     string
		handler  PermissionApprovalHandler
		wantText string
	}{
		{name: "denied", handler: func(context.Context, PermissionRequest) bool { return false }, wantText: "permission denied"},
		{name: "no handler", wantText: "requires approval"},
	} {
		t.Run(test.name, func(t *testing.T) {
			registeredTool := &permissionTestTool{name: "command"}
			registry, err := NewRegistry(ToolRegistration{
				Tool:     registeredTool,
				Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionCommand},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := registry.SetPermissionMode(PermissionModeAuto); err != nil {
				t.Fatal(err)
			}
			registry.SetPermissionApprovalHandler(test.handler)

			result := registry.Run(context.Background(), "command", json.RawMessage(`{}`))
			if result.Err == nil || !strings.Contains(result.Err.Error(), test.wantText) {
				t.Fatalf("error = %v, want text %q", result.Err, test.wantText)
			}
			if registeredTool.calls != 0 {
				t.Fatalf("tool ran %d times after approval was unavailable", registeredTool.calls)
			}
		})
	}
}

func TestSessionApprovalStoreRemembersApprovals(t *testing.T) {
	registeredTool := &permissionTestTool{name: "command"}
	registry, err := NewRegistry(ToolRegistration{
		Tool:     registeredTool,
		Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionCommand},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	approvals := 0
	registry.SetPermissionApprovalHandler(func(_ context.Context, _ PermissionRequest) bool {
		approvals++
		return true
	})

	store := NewSessionApprovalStore(nil)
	ctx := WithSessionApprovalStore(context.Background(), store)

	// First call requires approval
	res1 := registry.Run(ctx, "command", json.RawMessage(`{"cmd": "git status"}`))
	if res1.Err != nil {
		t.Fatalf("first run failed: %v", res1.Err)
	}
	if approvals != 1 {
		t.Fatalf("expected 1 approval, got %d", approvals)
	}

	// Second call with identical arguments (different whitespace/formatting) should NOT require approval
	res2 := registry.Run(ctx, "command", json.RawMessage(`{  "cmd":   "git status"  }`))
	if res2.Err != nil {
		t.Fatalf("second run failed: %v", res2.Err)
	}
	if approvals != 1 {
		t.Fatalf("expected approvals to stay 1, got %d", approvals)
	}

	// Third call with different argument requires fresh approval
	res3 := registry.Run(ctx, "command", json.RawMessage(`{"cmd": "git log"}`))
	if res3.Err != nil {
		t.Fatalf("third run failed: %v", res3.Err)
	}
	if approvals != 2 {
		t.Fatalf("expected 2 approvals for new argument, got %d", approvals)
	}
}

func TestAutoModeModelReview(t *testing.T) {
	registeredTool := &permissionTestTool{name: "command"}
	registry, err := NewRegistry(ToolRegistration{
		Tool:     registeredTool,
		Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionCommand},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(PermissionModeAuto); err != nil {
		t.Fatal(err)
	}

	interactiveApprovals := 0
	registry.SetPermissionApprovalHandler(func(_ context.Context, _ PermissionRequest) bool {
		interactiveApprovals++
		return true
	})

	store := NewSessionApprovalStore(nil)
	ctx := WithSessionApprovalStore(context.Background(), store)

	// 1. Safe review -> auto approved without interactive prompt
	registry.SetPermissionAutoReviewHandler(func(_ context.Context, req PermissionRequest) (AutoReviewResult, error) {
		return AutoReviewResult{Decision: AutoReviewApprove, Reason: "safe dev test"}, nil
	})
	res1 := registry.Run(ctx, "command", json.RawMessage(`{"command": "echo test"}`))
	if res1.Err != nil {
		t.Fatalf("safe run failed: %v", res1.Err)
	}
	if interactiveApprovals != 0 {
		t.Fatalf("expected 0 interactive approvals for safe review, got %d", interactiveApprovals)
	}

	// Subsequent run is also reviewed and auto approved without prompt
	res1Repeat := registry.Run(ctx, "command", json.RawMessage(`{"command": "echo test"}`))
	if res1Repeat.Err != nil {
		t.Fatalf("repeated run failed: %v", res1Repeat.Err)
	}
	if interactiveApprovals != 0 {
		t.Fatalf("expected 0 interactive approvals for repeated run, got %d", interactiveApprovals)
	}

	// 2. Unsafe review -> falls back to interactive approval
	registry.SetPermissionAutoReviewHandler(func(_ context.Context, req PermissionRequest) (AutoReviewResult, error) {
		return AutoReviewResult{Decision: AutoReviewAskUser, Reason: "destructive operation"}, nil
	})
	res2 := registry.Run(ctx, "command", json.RawMessage(`{"cmd": "rm -rf /"}`))
	if res2.Err != nil {
		t.Fatalf("unsafe run failed: %v", res2.Err)
	}
	if interactiveApprovals != 1 {
		t.Fatalf("expected 1 interactive approval for unsafe review fallback, got %d", interactiveApprovals)
	}

	// 3. Error in review -> falls back to interactive approval
	registry.SetPermissionAutoReviewHandler(func(_ context.Context, req PermissionRequest) (AutoReviewResult, error) {
		return AutoReviewResult{Decision: AutoReviewAskUser, Reason: "review timeout"}, errors.New("timeout")
	})
	res3 := registry.Run(ctx, "command", json.RawMessage(`{"cmd": "git push --force"}`))
	if res3.Err != nil {
		t.Fatalf("error review run failed: %v", res3.Err)
	}
	if interactiveApprovals != 2 {
		t.Fatalf("expected 2 interactive approvals after review error fallback, got %d", interactiveApprovals)
	}
}

func TestApprovalDecisionAllowOnceDoesNotPersist(t *testing.T) {
	helper := sandboxHelperForTest(t)
	workspace := t.TempDir()
	registry, err := NewDefaultRegistry(workspace, RegistryOptions{SandboxHelperPath: helper})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}

	interactivePrompts := 0
	decision := ApprovalAllowOnce
	registry.SetPermissionApprovalDecisionHandler(func(_ context.Context, req PermissionRequest) ApprovalDecision {
		interactivePrompts++
		return decision
	})

	store := NewSessionApprovalStore(nil)
	ctx := WithSessionApprovalStore(context.Background(), store)

	// First call -> prompts user, allows once
	res1 := registry.Run(ctx, "command", json.RawMessage(`{"command":"echo test","sandbox_permissions":"network","justification":"exercise network approval"}`))
	if res1.Err != nil {
		t.Fatalf("first run failed: %v", res1.Err)
	}
	if interactivePrompts != 1 {
		t.Fatalf("expected 1 prompt, got %d", interactivePrompts)
	}
	if len(store.Snapshot()) != 0 {
		t.Fatalf("expected 0 saved approvals after allow_once, got %d", len(store.Snapshot()))
	}

	// Second identical call -> must prompt again because allow_once was not saved
	res2 := registry.Run(ctx, "command", json.RawMessage(`{"command":"echo test","sandbox_permissions":"network","justification":"exercise network approval"}`))
	if res2.Err != nil {
		t.Fatalf("second run failed: %v", res2.Err)
	}
	if interactivePrompts != 2 {
		t.Fatalf("expected 2 prompts, got %d", interactivePrompts)
	}

	// Now switch decision to allow_session
	decision = ApprovalAllowSession
	res3 := registry.Run(ctx, "command", json.RawMessage(`{"command":"echo test","sandbox_permissions":"network","justification":"exercise network approval"}`))
	if res3.Err != nil {
		t.Fatalf("third run failed: %v", res3.Err)
	}
	if interactivePrompts != 3 {
		t.Fatalf("expected 3 prompts, got %d", interactivePrompts)
	}
	if len(store.Snapshot()) != 1 {
		t.Fatalf("expected 1 saved approval after allow_session, got %d", len(store.Snapshot()))
	}

	// A new explanation alone must not invalidate the session grant.
	res4 := registry.Run(ctx, "command", json.RawMessage(`{"command":"echo test","sandbox_permissions":"network","justification":"check again"}`))
	if res4.Err != nil {
		t.Fatalf("fourth run failed: %v", res4.Err)
	}
	if interactivePrompts != 3 {
		t.Fatalf("expected still 3 prompts after session approval, got %d", interactivePrompts)
	}
}

func TestApprovalFingerprintInvalidation(t *testing.T) {
	store := NewSessionApprovalStore(nil)
	store.Add(publictool.SessionApproval{
		Tool:        "command",
		Arguments:   NormalizeArguments(json.RawMessage(`{"command":"echo test"}`)),
		Fingerprint: "ws=/first;mode=workspace;net=true",
	})

	// Matching fingerprint -> allows
	if !store.Allows("command", json.RawMessage(`{"command":"echo test"}`), "ws=/first;mode=workspace;net=true") {
		t.Fatal("expected store to allow identical fingerprint")
	}

	// Changed environment / fingerprint -> invalidates, does not allow
	if store.Allows("command", json.RawMessage(`{"command":"echo test"}`), "ws=/second;mode=workspace;net=true") {
		t.Fatal("expected store to reject when fingerprint changed")
	}
}

// The legacy "ask" mode was folded into "auto"; accepting it again would keep a
// fifth mode alive in every switch.
func TestSetPermissionModeRejectsTheRetiredAskMode(t *testing.T) {
	settings := newPermissionSettings(PermissionModeWorkspace)
	if err := settings.setMode(PermissionMode("ask")); err == nil {
		t.Fatal("expected the retired ask mode to be rejected")
	}
	if got := settings.modeValue(); got != PermissionModeWorkspace {
		t.Fatalf("rejected mode still changed the setting: %q", got)
	}
}

func TestPermissionAndPlanMatrix(t *testing.T) {
	metadata := map[string]model.ToolMetadata{
		"read_file":    {PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		"write_file":   {PermissionClass: model.ToolPermissionWorkspaceWrite},
		"command":      {PermissionClass: model.ToolPermissionCommand},
		"command_stop": {PermissionClass: model.ToolPermissionCommand},
		"web_fetch":    {PermissionClass: model.ToolPermissionNetwork, ReadOnly: true},
		"unclass_ro":   {ReadOnly: true},
		"unclass_rw":   {ReadOnly: false},
	}
	toolNames := []string{"read_file", "write_file", "command", "command_stop", "web_fetch", "unclass_ro", "unclass_rw"}

	type expectation struct {
		avail      ToolAvailabilityStatus
		execDenied bool
		needsAppr  bool
		autoReview bool
	}
	wantMatrix := map[PermissionMode]map[bool]map[string]expectation{
		PermissionModeReadOnly: {
			false: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolDeniedByPermissionMode},
				"command":      {avail: ToolDeniedByPermissionMode},
				"command_stop": {avail: ToolDeniedByPermissionMode},
				"web_fetch":    {avail: ToolDeniedByPermissionMode},
				"unclass_ro":   {avail: ToolAvailable, needsAppr: true},
				"unclass_rw":   {avail: ToolAvailable, needsAppr: true},
			},
			true: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolDeniedByPermissionMode},
				"command":      {avail: ToolDeniedByPermissionMode},
				"command_stop": {avail: ToolDeniedByPermissionMode},
				"web_fetch":    {avail: ToolDeniedByPermissionMode},
				"unclass_ro":   {avail: ToolAvailable, needsAppr: true},
				"unclass_rw":   {avail: ToolAvailable, needsAppr: true},
			},
		},
		PermissionModeWorkspace: {
			false: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolAvailable},
				"command":      {avail: ToolAvailable, needsAppr: true},
				"command_stop": {avail: ToolAvailable, needsAppr: true},
				"web_fetch":    {avail: ToolAvailable, needsAppr: true},
				"unclass_ro":   {avail: ToolAvailable, needsAppr: true},
				"unclass_rw":   {avail: ToolAvailable, needsAppr: true},
			},
			true: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolAvailable, execDenied: true},
				"command":      {avail: ToolAvailable, execDenied: true},
				"command_stop": {avail: ToolAvailable, execDenied: true},
				"web_fetch":    {avail: ToolAvailable, needsAppr: true},
				"unclass_ro":   {avail: ToolAvailable, needsAppr: true},
				"unclass_rw":   {avail: ToolAvailable, needsAppr: true},
			},
		},
		PermissionModeAuto: {
			false: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolAvailable},
				"command":      {avail: ToolAvailable, autoReview: true},
				"command_stop": {avail: ToolAvailable, autoReview: true},
				"web_fetch":    {avail: ToolAvailable, autoReview: true},
				"unclass_ro":   {avail: ToolAvailable, needsAppr: true},
				"unclass_rw":   {avail: ToolAvailable, needsAppr: true},
			},
			true: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolAvailable, execDenied: true},
				"command":      {avail: ToolAvailable, execDenied: true},
				"command_stop": {avail: ToolAvailable, execDenied: true},
				"web_fetch":    {avail: ToolAvailable, autoReview: true},
				"unclass_ro":   {avail: ToolAvailable, needsAppr: true},
				"unclass_rw":   {avail: ToolAvailable, needsAppr: true},
			},
		},
		PermissionModeFullAccess: {
			false: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolAvailable},
				"command":      {avail: ToolAvailable},
				"command_stop": {avail: ToolAvailable},
				"web_fetch":    {avail: ToolAvailable},
				"unclass_ro":   {avail: ToolAvailable},
				"unclass_rw":   {avail: ToolAvailable},
			},
			true: {
				"read_file":    {avail: ToolAvailable},
				"write_file":   {avail: ToolAvailable, execDenied: true},
				"command":      {avail: ToolAvailable, execDenied: true},
				"command_stop": {avail: ToolAvailable, execDenied: true},
				"web_fetch":    {avail: ToolAvailable},
				"unclass_ro":   {avail: ToolAvailable},
				"unclass_rw":   {avail: ToolAvailable},
			},
		},
	}

	for _, mode := range PermissionModes() {
		for _, planMode := range []bool{false, true} {
			name := string(mode)
			if planMode {
				name += "+plan"
			}
			t.Run(name, func(t *testing.T) {
				tools := make(map[string]*permissionTestTool, len(toolNames))
				regs := make([]ToolRegistration, 0, len(toolNames))
				for _, tn := range toolNames {
					tl := &permissionTestTool{name: tn}
					tools[tn] = tl
					regs = append(regs, ToolRegistration{Tool: tl, Metadata: metadata[tn]})
				}
				registry, err := NewRegistry(regs...)
				if err != nil {
					t.Fatal(err)
				}
				if err := registry.SetPermissionMode(mode); err != nil {
					t.Fatal(err)
				}
				approvals := map[string]int{}
				reviews := map[string]int{}
				registry.SetPermissionApprovalHandler(func(_ context.Context, req PermissionRequest) bool {
					approvals[req.Tool]++
					return true
				})
				registry.SetPermissionAutoReviewHandler(func(_ context.Context, req PermissionRequest) (AutoReviewResult, error) {
					reviews[req.Tool]++
					return AutoReviewResult{Decision: AutoReviewApprove, Reason: "safe"}, nil
				})

				ctx := WithPlanMode(context.Background(), planMode)
				for _, tn := range toolNames {
					want := wantMatrix[mode][planMode][tn]
					if got := registry.ToolAvailability(ctx, tn, "", planMode); got != want.avail {
						t.Errorf("%s ToolAvailability = %v, want %v", tn, got, want.avail)
					}
					res := registry.Run(ctx, tn, json.RawMessage(`{}`))
					if want.avail == ToolAvailable && !want.execDenied {
						if res.Err != nil {
							t.Errorf("%s Run failed: %v", tn, res.Err)
						}
						if tools[tn].calls != 1 {
							t.Errorf("%s calls = %d, want 1", tn, tools[tn].calls)
						}
					} else {
						if res.Err == nil {
							t.Errorf("%s Run succeeded despite status=%v execDenied=%v", tn, want.avail, want.execDenied)
						}
						if tools[tn].calls != 0 {
							t.Errorf("%s calls = %d, want 0", tn, tools[tn].calls)
						}
					}
					wantAppr := 0
					if want.needsAppr {
						wantAppr = 1
					}
					if approvals[tn] != wantAppr {
						t.Errorf("%s approvals = %d, want %d", tn, approvals[tn], wantAppr)
					}
					wantRev := 0
					if want.autoReview {
						wantRev = 1
					}
					if reviews[tn] != wantRev {
						t.Errorf("%s auto-reviews = %d, want %d", tn, reviews[tn], wantRev)
					}
				}
			})
		}
	}
}

func TestSameNameCustomToolFollowsRegisteredMetadata(t *testing.T) {
	// A startup override named "command" registered with ReadOnly + WorkspaceRead
	// must be permitted in read-only and Plan modes because metadata drives checks.
	readCommand := &permissionTestTool{name: "command"}
	registry, err := NewDefaultRegistry(t.TempDir(), RegistryOptions{
		Tools: []ToolRegistration{{
			Tool: readCommand,
			Metadata: model.ToolMetadata{
				Category:        model.ToolCategory{Name: "command", Description: "Read-only command inspector."},
				PermissionClass: model.ToolPermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()

	if err := registry.SetPermissionMode(PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if status := registry.ToolAvailability(context.Background(), "command", "", true); status != ToolAvailable {
		t.Fatalf("read-only custom 'command' status = %v, want ToolAvailable", status)
	}
	if res := registry.Run(WithPlanMode(context.Background(), true), "command", json.RawMessage(`{}`)); res.Err != nil {
		t.Fatalf("read-only custom 'command' failed: %v", res.Err)
	}
	if readCommand.calls != 1 {
		t.Fatalf("calls = %d, want 1", readCommand.calls)
	}
}

func TestSessionApprovalAndPlanAuthCannotBypassModeOrPlanRestrictions(t *testing.T) {
	cmdTool := &permissionTestTool{name: "command"}
	writeTool := &permissionTestTool{name: "write_file"}
	registry, err := NewRegistry(
		ToolRegistration{Tool: cmdTool, Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionCommand}},
		ToolRegistration{Tool: writeTool, Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceWrite}},
	)
	if err != nil {
		t.Fatal(err)
	}

	store := NewSessionApprovalStore([]publictool.SessionApproval{
		{Tool: "command", Arguments: "{}", Fingerprint: registry.executionFingerprint(cmdTool, PermissionModeReadOnly)},
		{Tool: "command", Arguments: "{}", Fingerprint: registry.executionFingerprint(cmdTool, PermissionModeFullAccess)},
		{Tool: "write_file", Arguments: "{}", Fingerprint: registry.executionFingerprint(writeTool, PermissionModeReadOnly)},
		{Tool: "write_file", Arguments: "{}", Fingerprint: registry.executionFingerprint(writeTool, PermissionModeFullAccess)},
	})
	planAuth := publictool.PlanAuthorization{
		AllowedTools: []string{"command", "write_file"},
	}

	baseCtx := WithSessionApprovalStore(context.Background(), store)
	baseCtx = publictool.WithPlanAuthorization(baseCtx, planAuth)

	// Under read-only mode, neither session approvals, plan auth, nor preapproval can run command or write_file.
	if err := registry.SetPermissionMode(PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"command", "write_file"} {
		ctx := WithPreapprovedRequest(baseCtx, PreapprovedRequest{
			Decision:    ApprovalAllowSession,
			Tool:        name,
			Arguments:   json.RawMessage(`{}`),
			Fingerprint: registry.executionFingerprint(cmdTool, PermissionModeReadOnly),
		})
		if res := registry.Run(ctx, name, json.RawMessage(`{}`)); res.Err == nil {
			t.Fatalf("%s bypassed read-only mode", name)
		}
	}

	// Under read-only + Plan mode, approvals and plan auth still cannot bypass read-only permission mode.
	for _, ctxBase := range []context.Context{baseCtx, WithPlanMode(baseCtx, true)} {
		for _, name := range []string{"command", "write_file"} {
			ctx := WithPreapprovedRequest(ctxBase, PreapprovedRequest{
				Decision:    ApprovalAllowSession,
				Tool:        name,
				Arguments:   json.RawMessage(`{}`),
				Fingerprint: registry.executionFingerprint(cmdTool, PermissionModeReadOnly),
			})
			if res := registry.Run(ctx, name, json.RawMessage(`{}`)); res.Err == nil {
				t.Fatalf("%s bypassed read-only mode", name)
			}
		}
	}
	if cmdTool.calls != 0 || writeTool.calls != 0 {
		t.Fatalf("blocked tools ran: command=%d write_file=%d", cmdTool.calls, writeTool.calls)
	}

	// Under full-access + Plan mode, Plan mode keeps tools visible in the catalog,
	// blocks workspace-write execution, and fails closed on non-sandboxed command wrappers.
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	planCtx := WithPlanMode(baseCtx, true)
	for _, name := range []string{"command", "write_file"} {
		if status := registry.ToolAvailability(planCtx, name, "", true); status != ToolAvailable {
			t.Fatalf("%s ToolAvailability under full-access+plan = %v, want ToolAvailable", name, status)
		}
	}
	cmdPreapproved := WithPreapprovedRequest(planCtx, PreapprovedRequest{
		Decision:    ApprovalAllowSession,
		Tool:        "command",
		Arguments:   json.RawMessage(`{}`),
		Fingerprint: registry.executionFingerprint(cmdTool, PermissionModeFullAccess),
	})
	if res := registry.Run(cmdPreapproved, "command", json.RawMessage(`{}`)); res.Err == nil {
		t.Fatal("non-CommandTool command bypassed fail-closed Plan mode under full-access")
	}
	writePreapproved := WithPreapprovedRequest(planCtx, PreapprovedRequest{
		Decision:    ApprovalAllowSession,
		Tool:        "write_file",
		Arguments:   json.RawMessage(`{}`),
		Fingerprint: registry.executionFingerprint(writeTool, PermissionModeFullAccess),
	})
	if res := registry.Run(writePreapproved, "write_file", json.RawMessage(`{}`)); res.Err == nil {
		t.Fatal("write_file bypassed Plan mode write block under full-access")
	}
	if cmdTool.calls != 0 || writeTool.calls != 0 {
		t.Fatalf("full-access+plan tool calls: command=%d write_file=%d, want 0/0", cmdTool.calls, writeTool.calls)
	}
}

func TestOfflineCommandAndNetworkEscalation(t *testing.T) {
	r, err := NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	reviews, prompts := 0, 0
	r.SetPermissionAutoReviewHandler(func(context.Context, PermissionRequest) (AutoReviewResult, error) {
		reviews++
		return AutoReviewResult{Decision: AutoReviewApprove}, nil
	})
	r.SetPermissionApprovalDecisionHandler(func(context.Context, PermissionRequest) ApprovalDecision { prompts++; return ApprovalAllowOnce })
	net := json.RawMessage(`{"command":"echo ok","sandbox_permissions":"network","justification":"check connectivity"}`)
	for _, mode := range []string{"workspace", "auto"} {
		ctx := WithPermissionMode(context.Background(), mode)
		for range 20 {
			_, out, err := r.authorizedTool(ctx, "command", json.RawMessage(`{"command":"git status"}`))
			policy, ok := effectiveSandboxPolicyFromContext(out)
			if err != nil || !ok || policy.Network || policy.ReadOnlyWorkspace || reviews+prompts != 0 {
				t.Fatalf("%s offline: %v %+v reviews=%d prompts=%d", mode, err, policy, reviews, prompts)
			}
		}
		_, out, err := r.authorizedTool(ctx, "command", net)
		policy, ok := effectiveSandboxPolicyFromContext(out)
		if err != nil || !ok || !policy.Network || policy.PermissionMode != "workspace" || reviews+prompts != 1 || (mode == "auto") != (reviews == 1) {
			t.Fatalf("%s network: %v %+v reviews=%d prompts=%d", mode, err, policy, reviews, prompts)
		}
		reviews, prompts = 0, 0
	}
	for _, ctx := range []context.Context{WithPermissionMode(context.Background(), "read-only"), WithPlanMode(WithPermissionMode(context.Background(), "full-access"), true)} {
		if _, _, err := r.authorizedTool(ctx, "command", net); err == nil || prompts+reviews != 0 {
			t.Fatal("network escalation escaped isolation")
		}
	}
}
