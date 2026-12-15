package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	commandruntime "github.com/afterlune/lune/core/internal/command"
	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type loggingTestTool struct{}

func (loggingTestTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       "private_tool",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (loggingTestTool) Run(context.Context, json.RawMessage) Result {
	return Result{Output: "private-tool-output", Err: errors.New("private-tool-error")}
}

func TestExecuteCallLogsMetadataWithoutPayloads(t *testing.T) {
	previous := slog.Default()
	logs := &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	registry, err := NewRegistry(ToolRegistration{Tool: loggingTestTool{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	call := model.OutputFunctionCall{
		CallID:    "call-123",
		Name:      "private_tool",
		Arguments: `{"secret":"private-tool-arguments"}`,
	}
	registry.ExecuteCall(context.Background(), call)

	output := logs.String()
	for _, expected := range []string{"tool execution started", "tool execution finished", "tool=private_tool", "call_id=call-123", "failed=true"} {
		if !strings.Contains(output, expected) {
			t.Errorf("logs %q do not contain %q", output, expected)
		}
	}
	for _, private := range []string{"private-tool-arguments", "private-tool-output", "private-tool-error"} {
		if strings.Contains(output, private) {
			t.Errorf("logs contain private payload %q: %s", private, output)
		}
	}
}

func TestExecuteCallPublishesSanitizedLifecycleEvents(t *testing.T) {
	registry, err := NewRegistry(ToolRegistration{Tool: loggingTestTool{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	var events []ToolEvent
	registry.SetToolEventObserver(func(event ToolEvent) {
		events = append(events, event)
	})
	registry.ExecuteCall(context.Background(), model.OutputFunctionCall{
		CallID:    "call-456",
		Name:      "private_tool",
		Arguments: `{"secret":"private-tool-arguments"}`,
	})
	if len(events) != 2 {
		t.Fatalf("events = %#v, want start and finish", events)
	}
	if !events[0].Started || events[0].Name != "private_tool" || events[0].CallID != "call-456" {
		t.Errorf("start event = %#v", events[0])
	}
	finished := events[1]
	if finished.Started || finished.Name != "private_tool" || finished.CallID != "call-456" || !finished.Failed || finished.Canceled {
		t.Errorf("finish event = %#v", finished)
	}
	if finished.Duration < 0 {
		t.Errorf("finish duration = %s, want nonnegative duration", finished.Duration)
	}
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "private-tool-") {
			t.Errorf("event contains tool payload: %s", encoded)
		}
	}
}

func TestAgentIdentityFlowsThroughSharedToolAndApprovalHandlers(t *testing.T) {
	registry, err := NewRegistry(ToolRegistration{
		Tool:     loggingTestTool{},
		Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionNetwork, ReadOnly: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(PermissionModeAuto); err != nil {
		t.Fatal(err)
	}
	var approvedAgent string
	registry.SetPermissionApprovalHandler(func(_ context.Context, request PermissionRequest) bool {
		approvedAgent = request.AgentID
		return true
	})
	var events []ToolEvent
	registry.SetToolEventObserver(func(event ToolEvent) { events = append(events, event) })
	registry.ExecuteCall(model.WithAgentID(context.Background(), "reviewer"), model.OutputFunctionCall{
		CallID: "call-agent", Name: "private_tool", Arguments: `{}`,
	})
	if approvedAgent != "reviewer" {
		t.Fatalf("approval agent ID = %q, want reviewer", approvedAgent)
	}
	if len(events) != 2 || events[0].AgentID != "reviewer" || events[1].AgentID != "reviewer" {
		t.Fatalf("tool events = %#v, want both attributed to reviewer", events)
	}
}

func TestDefaultRegistryIncludesEveryBuiltInTool(t *testing.T) {
	registry, err := NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	defer registry.Close()
	if mode := registry.PermissionMode(); mode != PermissionModeWorkspace {
		t.Fatalf("default registry mode = %q, want workspace", mode)
	}
	want := map[string]model.ToolMetadata{
		"command":    {Category: model.ToolCategory{Name: "command", Description: "Run workspace commands."}, PermissionClass: model.ToolPermissionCommand, AlwaysVisible: true},
		"read_file":  {Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true},
		"read_image": {Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true},
		"write_file": {Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceWrite, AlwaysVisible: true},
		"edit_file":  {Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceWrite, AlwaysVisible: true},
		"web_search": {Category: model.ToolCategory{Name: "web", Description: "Search the web and fetch pages."}, PermissionClass: model.ToolPermissionNetwork, ReadOnly: true, AlwaysVisible: true},
		"web_fetch":  {Category: model.ToolCategory{Name: "web", Description: "Search the web and fetch pages."}, PermissionClass: model.ToolPermissionNetwork, ReadOnly: true, AlwaysVisible: true},
		"list_dir":   {Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true},
		"glob":       {Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true},
		"grep":       {Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true},
	}
	for _, definition := range registry.Definitions() {
		function, ok := definition.(model.FunctionTool)
		if !ok {
			t.Errorf("tool definition has type %T, want model.FunctionTool", definition)
			continue
		}
		if _, exists := want[function.Name]; !exists {
			t.Errorf("unexpected tool %q", function.Name)
			continue
		}
		metadata, exists := registry.ToolMetadata(function.Name)
		if !exists {
			t.Errorf("metadata missing for %q", function.Name)
			continue
		}
		if metadata != want[function.Name] {
			t.Errorf("metadata for %q = %#v, want %#v", function.Name, metadata, want[function.Name])
		}
		delete(want, function.Name)
	}
	for name := range want {
		t.Errorf("default registry is missing %q", name)
	}
}

type mcpWebOverrideTestTool struct {
	name string
}

func (tool mcpWebOverrideTestTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:        tool.name,
		Description: "MCP supplied definition",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (mcpWebOverrideTestTool) Run(context.Context, json.RawMessage) Result {
	return Result{Output: "MCP supplied result"}
}

func TestMCPToolGroupReplacesAndRestoresBuiltInWebTool(t *testing.T) {
	registry, err := NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	defer registry.Close()

	defaultDefinition := registry.tools["web_search"].Definition()
	defaultMetadata, ok := registry.ToolMetadata("web_search")
	if !ok {
		t.Fatal("default web_search metadata is missing")
	}

	registrations := []ToolRegistration{
		{
			Tool: mcpWebOverrideTestTool{name: "web_search"},
			Metadata: model.ToolMetadata{
				Category:        model.ToolCategory{Name: "mcp:search", Description: "MCP server search."},
				PermissionClass: model.ToolPermissionNetwork,
			},
		},
		{
			Tool: mcpWebOverrideTestTool{name: "unknown"},
			Metadata: model.ToolMetadata{
				Category:        model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."},
				PermissionClass: model.ToolPermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		},
	}
	if err := registry.ReplaceMCPGroup("search", "mcp/1/search", registrations); err == nil {
		t.Fatal("MCP group with an unknown target was accepted")
	}
	if got := registry.tools["web_search"].Definition(); !reflect.DeepEqual(got, defaultDefinition) {
		t.Fatalf("failed group update changed web_search definition: %#v", got)
	}

	if err := registry.ReplaceMCPGroup("search", "mcp/1/search", registrations[:1]); err != nil {
		t.Fatalf("ReplaceMCPGroup: %v", err)
	}
	if got := registry.tools["web_search"].Definition().Description; got != "MCP supplied definition" {
		t.Fatalf("override description = %q", got)
	}
	if got, ok := registry.ToolMetadata("web_search"); !ok || got != defaultMetadata {
		t.Fatalf("override metadata = %#v, %v, want built-in metadata %#v", got, ok, defaultMetadata)
	}
	if err := registry.ReplaceGroup("other", []ToolRegistration{{
		Tool: mcpWebOverrideTestTool{name: "web_fetch"},
		Metadata: model.ToolMetadata{
			Category:        model.ToolCategory{Name: "web", Description: "Search the web and fetch pages."},
			PermissionClass: model.ToolPermissionNetwork,
			ReadOnly:        true,
			AlwaysVisible:   true,
		},
	}}); err == nil {
		t.Fatal("ordinary tool groups can replace built-in tools")
	}
	if err := registry.ReplaceMCPGroup("search", "mcp/1/search", nil); err != nil {
		t.Fatalf("remove MCP override: %v", err)
	}
	if got := registry.tools["web_search"].Definition(); !reflect.DeepEqual(got, defaultDefinition) {
		t.Fatalf("removing MCP override did not restore web_search: %#v", got)
	}
}

func TestHostToolRegistrationsPreserveAlwaysVisibleMetadata(t *testing.T) {
	registrations, err := HostToolRegistrations([]publictool.Registration{
		{
			Tool: publicRegistrationTestTool{name: "host_eager"},
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "host", Description: "Host tools."},
				PermissionClass: publictool.PermissionWorkspaceRead,
				ReadOnly:        true, AlwaysVisible: true,
			},
		},
		{
			Tool: publicRegistrationTestTool{name: "host_deferred"},
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "host", Description: "Host tools."},
				PermissionClass: publictool.PermissionWorkspaceRead,
				ReadOnly:        true,
			},
		},
	})
	if err != nil {
		t.Fatalf("HostToolRegistrations: %v", err)
	}
	if len(registrations) != 2 || !registrations[0].Metadata.AlwaysVisible || registrations[1].Metadata.AlwaysVisible {
		t.Fatalf("converted metadata = %#v, want eager then deferred", registrations)
	}
}

type publicRegistrationTestTool struct{ name string }

func (tool publicRegistrationTestTool) Definition() publictool.Definition {
	return publictool.Definition{
		Name: tool.name, Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (publicRegistrationTestTool) Run(context.Context, json.RawMessage) publictool.Result {
	return publictool.Result{Output: "ok"}
}

func TestDefaultRegistryFailsClosedWhenSandboxHelperIsUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	registry, err := NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	defer registry.Close()
	approvals := 0
	registry.SetPermissionApprovalHandler(func(context.Context, PermissionRequest) bool {
		approvals++
		return true
	})

	result := registry.Run(context.Background(), "command", json.RawMessage(`{"command":"exit 0"}`))
	if approvals != 1 {
		t.Fatalf("command approvals = %d, want one approval before sandbox execution", approvals)
	}
	if result.Err == nil || !strings.Contains(result.Err.Error(), "kernel sandbox helper") {
		t.Fatalf("command result error = %v, want fail-closed sandbox helper error", result.Err)
	}
}

func TestCustomRegistryDefaultsToReadOnly(t *testing.T) {
	uncategorized, err := NewRegistry(ToolRegistration{Tool: privateNamedTool{name: "custom_tool"}})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if mode := uncategorized.PermissionMode(); mode != PermissionModeReadOnly {
		t.Errorf("NewRegistry mode = %q, want read-only", mode)
	}
	if result := uncategorized.Run(context.Background(), "custom_tool", json.RawMessage(`{}`)); result.Err == nil {
		t.Error("NewRegistry ran an unrecognized custom tool in its default read-only mode")
	}

	categorized, err := NewRegistry(ToolRegistration{
		Tool:     privateNamedTool{name: "custom_tool"},
		Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "custom", Description: "Custom tools."}},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if mode := categorized.PermissionMode(); mode != PermissionModeReadOnly {
		t.Errorf("categorized registry mode = %q, want read-only", mode)
	}
	if result := categorized.Run(context.Background(), "custom_tool", json.RawMessage(`{}`)); result.Err == nil {
		t.Error("categorized registry ran an unclassified custom tool in its default read-only mode")
	}
}

func TestCategorizedRegistryPreservesCategoryAndToolOrder(t *testing.T) {
	first := loggingTestTool{}
	second := privateNamedTool{name: "second_tool"}
	registry, err := NewRegistry(
		ToolRegistration{Tool: first, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Workspace files."}}},
		ToolRegistration{Tool: second, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Workspace files."}}},
		ToolRegistration{Tool: privateNamedTool{name: "web_tool"}, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "web", Description: "Web access."}}},
	)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	categories := registry.Categories()
	if len(categories) != 2 || categories[0].Name != "files" || categories[1].Name != "web" {
		t.Fatalf("categories = %#v, want files then web", categories)
	}
	definitions := registry.DefinitionsForCategory("files")
	if len(definitions) != 2 {
		t.Fatalf("files definitions = %d, want 2", len(definitions))
	}
	firstDefinition, firstOK := definitions[0].(model.FunctionTool)
	secondDefinition, secondOK := definitions[1].(model.FunctionTool)
	if !firstOK || !secondOK || firstDefinition.Name != "private_tool" || secondDefinition.Name != "second_tool" {
		t.Fatalf("files definitions = %#v, want registration order", definitions)
	}
}

func TestRegistrySnapshotsToolDefinitionsOnRegistration(t *testing.T) {
	strict := false
	definitionTool := &snapshotDefinitionTool{definition: model.FunctionTool{
		Name:       "snapshot_tool",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
		Strict:     &strict,
	}}
	registry, err := NewRegistry(ToolRegistration{
		Tool: definitionTool,
		Metadata: model.ToolMetadata{Category: model.ToolCategory{
			Name: "snapshot", Description: "Snapshot tools.",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if definitionTool.calls != 1 {
		t.Fatalf("Definition calls after registration = %d, want 1", definitionTool.calls)
	}

	definitionTool.definition.Parameters[0] = '!'
	*definitionTool.definition.Strict = true
	first := registry.Definitions()[0].(model.FunctionTool)
	first.Parameters[0] = '!'
	*first.Strict = true
	second := registry.Definitions()[0].(model.FunctionTool)
	if string(second.Parameters) != `{"type":"object","properties":{},"required":[],"additionalProperties":false}` {
		t.Errorf("definition parameters changed after registration or return: %s", second.Parameters)
	}
	if second.Strict == nil || *second.Strict {
		t.Errorf("definition strict flag = %v, want false", second.Strict)
	}
	_ = registry.DefinitionsForCategory("snapshot")
	if definitionTool.calls != 1 {
		t.Errorf("Definition calls after reads = %d, want 1", definitionTool.calls)
	}
	if !registry.Unregister("snapshot_tool") {
		t.Fatal("Unregister returned false for registered tool")
	}
	if got := registry.Definitions(); len(got) != 0 {
		t.Errorf("definitions after unregister = %#v, want empty", got)
	}
	if got := registry.DefinitionsForCategory("snapshot"); len(got) != 0 {
		t.Errorf("category definitions after unregister = %#v, want empty", got)
	}
}

func TestCategorizedRegistryRejectsInconsistentCategoryMetadata(t *testing.T) {
	_, err := NewRegistry(
		ToolRegistration{Tool: loggingTestTool{}, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Workspace files."}}},
		ToolRegistration{Tool: privateNamedTool{name: "second_tool"}, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Different description."}}},
	)
	if err == nil {
		t.Fatal("expected inconsistent category descriptions to fail")
	}
}

func TestRegistryDoesNotMixCategorizedAndUncategorizedTools(t *testing.T) {
	registry, err := NewRegistry(ToolRegistration{Tool: loggingTestTool{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(ToolRegistration{Tool: privateNamedTool{name: "second_tool"}, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Workspace files."}}}); err == nil {
		t.Fatal("expected a categorized tool to be rejected after an uncategorized tool")
	}

	categorized, err := NewRegistry(ToolRegistration{
		Tool:     loggingTestTool{},
		Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Workspace files."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := categorized.Register(ToolRegistration{Tool: privateNamedTool{name: "second_tool"}}); err == nil {
		t.Fatal("expected an uncategorized tool to be rejected from a categorized registry")
	}
}

func TestDefaultRegistryCategorizesBuiltInTools(t *testing.T) {
	registry, err := NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	defer registry.Close()
	want := map[string][]string{
		"files":   {"list_dir", "glob", "grep", "read_file", "read_image", "write_file", "edit_file"},
		"command": {"command"},
		"web":     {"web_search", "web_fetch"},
	}
	if categories := registry.Categories(); len(categories) != 3 || categories[0].Name != "files" || categories[1].Name != "command" || categories[2].Name != "web" {
		t.Fatalf("categories = %#v, want files, command, web", categories)
	}
	for category, expectedNames := range want {
		definitions := registry.DefinitionsForCategory(category)
		if len(definitions) != len(expectedNames) {
			t.Errorf("%s definitions = %d, want %d", category, len(definitions), len(expectedNames))
			continue
		}
		for index, expectedName := range expectedNames {
			definition, ok := definitions[index].(model.FunctionTool)
			if !ok || definition.Name != expectedName {
				t.Errorf("%s definition %d = %#v, want %q", category, index, definitions[index], expectedName)
			}
		}
	}
}

func TestUserQuestionToolNameIsReserved(t *testing.T) {
	_, err := NewRegistry(ToolRegistration{Tool: privateNamedTool{name: model.UserQuestionToolName}})
	if err == nil || !strings.Contains(err.Error(), model.UserQuestionToolName) {
		t.Fatalf("register built-in user question name error = %v", err)
	}
}

type privateNamedTool struct{ name string }

func (t privateNamedTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (privateNamedTool) Run(context.Context, json.RawMessage) Result {
	return Result{Output: "ok"}
}

type snapshotDefinitionTool struct {
	definition model.FunctionTool
	calls      int
}

func (tool *snapshotDefinitionTool) Definition() model.FunctionTool {
	tool.calls++
	return tool.definition
}

func (*snapshotDefinitionTool) Run(context.Context, json.RawMessage) Result {
	return Result{Output: "ok"}
}

type timeoutAwareTool struct {
	name string
}

func (t timeoutAwareTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (timeoutAwareTool) Run(ctx context.Context, _ json.RawMessage) Result {
	<-ctx.Done()
	return Result{Err: ctx.Err()}
}

type staticPathAccessTool struct {
	name string
}

func (t staticPathAccessTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (staticPathAccessTool) Run(context.Context, json.RawMessage) Result {
	return Result{Output: "ok"}
}

func (staticPathAccessTool) PathAccessRequest(_ context.Context, arguments json.RawMessage) (*publictool.PathGrant, error) {
	var args struct {
		External bool `json:"external"`
	}
	if err := json.Unmarshal(arguments, &args); err == nil && args.External {
		return &publictool.PathGrant{Path: "/outside/workspace", Access: publictool.PathRead}, nil
	}
	return nil, nil
}

type stubVisibilityPolicy struct{}

func (stubVisibilityPolicy) Authorize(context.Context, publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	return publictool.PermissionVerdict{Decision: publictool.PermissionAllow}, nil
}

func TestRegistryMetadataTimeoutAndCanExecuteWithoutApproval(t *testing.T) {
	registry, err := NewRegistry(
		ToolRegistration{
			Tool: timeoutAwareTool{name: "slow_read"},
			Metadata: model.ToolMetadata{
				PermissionClass: model.ToolPermissionWorkspaceRead,
				ReadOnly:        true,
				Timeout:         25 * time.Millisecond,
			},
		},
		ToolRegistration{
			Tool: staticPathAccessTool{name: "path_read"},
			Metadata: model.ToolMetadata{
				PermissionClass: model.ToolPermissionWorkspaceRead,
				ReadOnly:        true,
			},
		},
		ToolRegistration{
			Tool: privateNamedTool{name: "net_tool"},
			Metadata: model.ToolMetadata{
				PermissionClass: model.ToolPermissionNetwork,
				ReadOnly:        true,
			},
		},
	)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := registry.SetPermissionMode(PermissionModeWorkspace); err != nil {
		t.Fatalf("SetPermissionMode: %v", err)
	}

	result := registry.Run(context.Background(), "slow_read", json.RawMessage(`{}`))
	if !errors.Is(result.Err, context.DeadlineExceeded) {
		t.Fatalf("slow_read err = %v, want context.DeadlineExceeded", result.Err)
	}

	ctx := context.Background()
	if !registry.CanExecuteWithoutApproval(ctx, model.OutputFunctionCall{CallID: "1", Name: "path_read", Arguments: `{"external":false}`}) {
		t.Fatal("expected workspace-scoped path_read to pass CanExecuteWithoutApproval")
	}
	if registry.CanExecuteWithoutApproval(ctx, model.OutputFunctionCall{CallID: "2", Name: "path_read", Arguments: `{"external":true}`}) {
		t.Fatal("expected external ungranted path_read to fail CanExecuteWithoutApproval")
	}
	if registry.CanExecuteWithoutApproval(ctx, model.OutputFunctionCall{CallID: "3", Name: "net_tool", Arguments: `{}`}) {
		t.Fatal("expected network tool requiring approval in workspace mode to fail CanExecuteWithoutApproval")
	}

	registry.SetPermissionPolicy(stubVisibilityPolicy{})
	if registry.CanExecuteWithoutApproval(ctx, model.OutputFunctionCall{CallID: "4", Name: "path_read", Arguments: `{"external":false}`}) {
		t.Fatal("expected CanExecuteWithoutApproval to return false when custom PermissionPolicy is set")
	}
}

type inputClassifiedTool struct {
	name string
}

func (t inputClassifiedTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string"},"panic":{"type":"boolean"}},"additionalProperties":false}`),
	}
}

func (inputClassifiedTool) Run(context.Context, json.RawMessage) Result {
	return Result{Output: "ok"}
}

func (inputClassifiedTool) IsConcurrencySafe(_ context.Context, raw json.RawMessage) bool {
	var args struct {
		Mode  string `json:"mode"`
		Panic bool   `json:"panic"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return false
	}
	if args.Panic {
		panic("classifier bug")
	}
	return args.Mode == "read"
}

func TestRegistryIsConcurrencySafeCallFailClosedAndFallback(t *testing.T) {
	registry, err := NewRegistry(
		ToolRegistration{
			Tool:     inputClassifiedTool{name: "mode_tool"},
			Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: false},
		},
		ToolRegistration{
			Tool:     privateNamedTool{name: "readonly_fallback"},
			Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		},
		ToolRegistration{
			Tool:     privateNamedTool{name: "write_fallback"},
			Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceWrite, ReadOnly: false},
		},
	)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	ctx := context.Background()
	if !registry.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{CallID: "1", Name: "mode_tool", Arguments: `{"mode":"read"}`}) {
		t.Fatal("expected mode_tool(mode=read) to be concurrency-safe")
	}
	if registry.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{CallID: "2", Name: "mode_tool", Arguments: `{"mode":"write"}`}) {
		t.Fatal("expected mode_tool(mode=write) to be exclusive")
	}
	if registry.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{CallID: "3", Name: "mode_tool", Arguments: `{invalid json`}) {
		t.Fatal("expected invalid JSON arguments to fail closed (exclusive)")
	}
	if registry.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{CallID: "4", Name: "mode_tool", Arguments: `{"panic":true}`}) {
		t.Fatal("expected panicking classifier to fail closed (exclusive)")
	}
	if !registry.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{CallID: "5", Name: "readonly_fallback", Arguments: `{}`}) {
		t.Fatal("expected ReadOnly fallback tool to be concurrency-safe")
	}
	if registry.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{CallID: "6", Name: "write_fallback", Arguments: `{}`}) {
		t.Fatal("expected non-ReadOnly fallback tool to be exclusive")
	}
	if registry.IsConcurrencySafeCall(ctx, model.OutputFunctionCall{CallID: "7", Name: "unknown_tool", Arguments: `{}`}) {
		t.Fatal("expected unknown tool to be exclusive")
	}
}

type staticResultTool struct {
	name   string
	result Result
}

func (t staticResultTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t staticResultTool) Run(context.Context, json.RawMessage) Result {
	return t.result
}

type funcCommandExecutor func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error)

func (f funcCommandExecutor) Execute(ctx context.Context, req publictool.CommandRequest) (publictool.CommandResult, error) {
	return f(ctx, req)
}

func TestUnifiedToolOutputBudgetingPreservesCommandLimitAndUnlimitedLines(t *testing.T) {
	spillDir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", spillDir)

	largePlain := strings.Repeat("plain-tool-line\n", 6000) // ~96 KB (> 64 KB)
	shortLines := strings.Repeat("s\n", 3000)               // 6 KB (> 2000 lines, < 64 KB)
	cmdLarge := strings.Repeat("0123456789abcdef\n", 5000) + "CMD_TAIL_MARKER\n"

	var cmdOutput string
	registry, err := NewDefaultRegistry(t.TempDir(), RegistryOptions{
		CommandExecutor: funcCommandExecutor(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
			return publictool.CommandResult{Output: cmdOutput}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeFullAccess)

	cat := model.ToolCategory{Name: "custom", Description: "Custom test tools"}
	for _, reg := range []ToolRegistration{
		{
			Tool:     staticResultTool{name: "custom_large", result: Result{Output: largePlain}},
			Metadata: model.ToolMetadata{Category: cat, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		},
		{
			Tool:     staticResultTool{name: "custom_err", result: Result{Output: largePlain, Err: errors.New("tail-failure")}},
			Metadata: model.ToolMetadata{Category: cat, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		},
		{
			Tool:     staticResultTool{name: "custom_short_lines", result: Result{Output: shortLines}},
			Metadata: model.ToolMetadata{Category: cat, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		},
	} {
		if err := registry.Register(reg); err != nil {
			t.Fatal(err)
		}
	}

	var events []ToolEvent
	registry.SetToolEventObserver(func(ev ToolEvent) {
		if !ev.Started {
			events = append(events, ev)
		}
	})

	var truncNotifications int
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: "budget-sess", InvocationID: "inv-plain"})
	ctx = publictool.WithOutputObserver(ctx, func(int) { truncNotifications++ })

	// 1. Plain custom tool > 64 KB is budgeted, spilled to session subdir, notifies once, and sets Details.Truncated.
	out, err := registry.ExecuteCallRecoverable(ctx, model.OutputFunctionCall{CallID: "c1", Name: "custom_large", Arguments: `{}`})
	if err != nil || out.Output.Text == nil {
		t.Fatalf("custom_large = %#v, err=%v", out, err)
	}
	if !strings.Contains(*out.Output.Text, "Warning: truncated output") || !strings.Contains(*out.Output.Text, filepath.Join(spillDir, sessionOutputSubdir("budget-sess"))) {
		t.Fatalf("expected session-scoped spill notice in custom_large output, got tail: %q", (*out.Output.Text)[len(*out.Output.Text)-200:])
	}
	if truncNotifications != 1 {
		t.Fatalf("truncNotifications = %d, want 1", truncNotifications)
	}
	if len(events) != 1 || events[0].Details == nil || !events[0].Details.Truncated || events[0].Details.OriginalBytes != len(largePlain) {
		t.Fatalf("ToolEvent Details = %#v, want Truncated=true OriginalBytes=%d", events[0].Details, len(largePlain))
	}

	// 2. Plain custom tool > 64 KB with Err preserves Error suffix after head-truncation.
	errOut, err := registry.ExecuteCallRecoverable(publictool.WithInvocationID(ctx, "inv-err"), model.OutputFunctionCall{CallID: "c2", Name: "custom_err", Arguments: `{}`})
	if err != nil || errOut.Output.Text == nil {
		t.Fatalf("custom_err = %#v, err=%v", errOut, err)
	}
	if !strings.HasSuffix(*errOut.Output.Text, "\nError: tail-failure") || !strings.Contains(*errOut.Output.Text, "Warning: truncated output") {
		t.Fatalf("expected truncated output preserving trailing Error, got tail: %q", (*errOut.Output.Text)[len(*errOut.Output.Text)-200:])
	}

	// 3. 3000 short lines (< 64 KB) stay untruncated (unlimited default lines).
	truncNotifications = 0
	shortOut, err := registry.ExecuteCallRecoverable(publictool.WithInvocationID(ctx, "inv-short"), model.OutputFunctionCall{CallID: "c3", Name: "custom_short_lines", Arguments: `{}`})
	if err != nil || shortOut.Output.Text == nil || *shortOut.Output.Text != shortLines || truncNotifications != 0 {
		t.Fatalf("custom_short_lines modified unexpectedly: err=%v len=%d notifications=%d", err, len(*shortOut.Output.Text), truncNotifications)
	}

	// 4. CommandTool keeps tail and is not double-truncated or double-notified.
	cmdOutput = strings.Repeat("a", 60*1024) // 60 KB (< 64 KB) must stay intact
	truncNotifications = 0
	cmdSmallOut, err := registry.ExecuteCallRecoverable(publictool.WithInvocationID(ctx, "inv-cmd-60k"), model.OutputFunctionCall{CallID: "c4", Name: "command", Arguments: `{"command":"echo 60k"}`})
	if err != nil || cmdSmallOut.Output.Text == nil || *cmdSmallOut.Output.Text != cmdOutput || truncNotifications != 0 {
		t.Fatalf("command 60KB output was modified: err=%v len=%d notifications=%d", err, len(*cmdSmallOut.Output.Text), truncNotifications)
	}

	cmdOutput = cmdLarge
	truncNotifications = 0
	cmdLargeOut, err := registry.ExecuteCallRecoverable(publictool.WithInvocationID(ctx, "inv-cmd-large"), model.OutputFunctionCall{CallID: "c5", Name: "command", Arguments: `{"command":"echo large"}`})
	if err != nil || cmdLargeOut.Output.Text == nil {
		t.Fatalf("command large = %#v, err=%v", cmdLargeOut, err)
	}
	if !strings.Contains(*cmdLargeOut.Output.Text, "CMD_TAIL_MARKER") {
		t.Fatalf("command output lost tail marker (possible double head-truncation)")
	}
	if count := strings.Count(*cmdLargeOut.Output.Text, "Warning: truncated output"); count != 1 {
		t.Fatalf("truncation notices count = %d, want 1", count)
	}
	if truncNotifications != 1 {
		t.Fatalf("command truncation notifications = %d, want 1", truncNotifications)
	}
}

type parityCommandStore struct {
	mu      sync.Mutex
	records map[string]commandruntime.Record
}

func (s *parityCommandStore) SaveCommand(_ context.Context, rec commandruntime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string]commandruntime.Record{}
	}
	s.records[rec.Info.SessionID+"\x00"+rec.Info.ID] = rec
	return nil
}

func (s *parityCommandStore) GetCommand(_ context.Context, sessionID, id string) (commandruntime.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[sessionID+"\x00"+id]
	if !ok {
		return commandruntime.Record{}, os.ErrNotExist
	}
	return rec, nil
}

func (s *parityCommandStore) ListCommands(_ context.Context, sessionID, _ string) ([]commandruntime.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []commandruntime.Record
	prefix := sessionID + "\x00"
	for k, rec := range s.records {
		if strings.HasPrefix(k, prefix) {
			out = append(out, rec)
		}
	}
	return out, nil
}

func (s *parityCommandStore) InterruptCommands(context.Context) error { return nil }

func commandNewForParityTest(t *testing.T, _ publictool.CommandExecutor) (*commandruntime.Manager, error) {
	t.Helper()
	store := &parityCommandStore{records: map[string]commandruntime.Record{}}
	blockingExec := funcCommandExecutor(func(ctx context.Context, _ publictool.CommandRequest) (publictool.CommandResult, error) {
		<-ctx.Done()
		return publictool.CommandResult{}, ctx.Err()
	})
	manager, err := commandruntime.New(context.Background(), store, blockingExec, publictool.CommandOptions{}, nil)
	if err != nil {
		return nil, err
	}
	if err := manager.OpenScope("parity-exec", context.Background()); err != nil {
		_ = manager.Close(context.Background())
		return nil, err
	}
	return manager, nil
}

func TestCanExecuteWithoutApprovalParityWithExecution(t *testing.T) {
	home := canonicalTestDir(t)
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(sshDir, "id_rsa")
	if err := os.WriteFile(credFile, []byte("SECRET_KEY"), 0o600); err != nil {
		t.Fatal(err)
	}

	ws := canonicalTestDir(t)
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(ws, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	readmePath := filepath.Join(ws, "README.md")
	if err := os.WriteFile(readmePath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink inside workspace pointing to sensitive credential.
	sshLink := filepath.Join(ws, "cred-link")
	if err := os.Symlink(credFile, sshLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	executor := funcCommandExecutor(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
		return publictool.CommandResult{Output: "ok"}, nil
	})
	registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()

	// Wire a real command.Manager so command_status Available + authorizeCommand are active.
	manager, err := commandNewForParityTest(t, executor)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = manager.Close(ctx)
	}()
	if err := registry.SetCommandManager(manager); err != nil {
		t.Fatal(err)
	}

	identity := publictool.CallIdentity{SessionID: "parity-sess", ExecutionID: "parity-exec", AgentID: "lead", InvocationID: "parity-inv"}
	baseCtx := publictool.WithCallIdentity(context.Background(), identity)

	// 1. Plan mode read_file targeting sensitive credential via workspace symlink -> false & denied.
	_ = registry.SetPermissionMode(PermissionModeWorkspace)
	planCtx := WithPlanMode(baseCtx, true)
	credReadCall := model.OutputFunctionCall{CallID: "p1", Name: "read_file", Arguments: `{"path":"cred-link"}`}
	if registry.CanExecuteWithoutApproval(planCtx, credReadCall) {
		t.Fatal("Plan mode read_file on sensitive credential symlink passed CanExecuteWithoutApproval")
	}
	if res := registry.Run(planCtx, credReadCall.Name, json.RawMessage(credReadCall.Arguments)); res.Err == nil {
		t.Fatal("expected Plan mode read_file on sensitive credential symlink to fail")
	}

	// 2. write_file / edit_file targeting protected .git/hooks/pre-commit in FullAccess -> false & denied.
	_ = registry.SetPermissionMode(PermissionModeFullAccess)
	hookWriteCall := model.OutputFunctionCall{CallID: "p2", Name: "write_file", Arguments: `{"path":".git/hooks/pre-commit","content":"x"}`}
	if registry.CanExecuteWithoutApproval(baseCtx, hookWriteCall) {
		t.Fatal("write_file on protected hook passed CanExecuteWithoutApproval")
	}
	if res := registry.Run(baseCtx, hookWriteCall.Name, json.RawMessage(hookWriteCall.Arguments)); res.Err == nil {
		t.Fatal("expected write_file on protected hook to fail")
	}

	// 3. Plan mode command when workspace is inside sensitive credential dir -> false & denied.
	sensWS := filepath.Join(sshDir, "repo")
	if err := os.MkdirAll(sensWS, 0o700); err != nil {
		t.Fatal(err)
	}
	sensReg, err := NewDefaultRegistry(sensWS, RegistryOptions{CommandExecutor: executor})
	if err != nil {
		t.Fatal(err)
	}
	defer sensReg.Close()
	_ = sensReg.SetPermissionMode(PermissionModeWorkspace)
	planCmdCall := model.OutputFunctionCall{CallID: "p3", Name: "command", Arguments: `{"command":"pwd"}`}
	if sensReg.CanExecuteWithoutApproval(planCtx, planCmdCall) {
		t.Fatal("Plan mode command inside sensitive credential dir passed CanExecuteWithoutApproval")
	}
	if res := sensReg.Run(planCtx, planCmdCall.Name, json.RawMessage(planCmdCall.Arguments)); res.Err == nil {
		t.Fatal("expected Plan mode command inside sensitive credential dir to fail")
	}

	// 4. NoInteractiveDecisions with unapproved high-risk command in FullAccess -> false & blocked.
	_ = registry.SetPermissionMode(PermissionModeFullAccess)
	noInteractCtx := publictool.WithNoInteractiveDecisions(baseCtx, true)
	highRiskCall := model.OutputFunctionCall{CallID: "p4", Name: "command", Arguments: `{"command":"rm -rf /tmp/parity-test"}`}
	if registry.CanExecuteWithoutApproval(noInteractCtx, highRiskCall) {
		t.Fatal("unapproved high-risk command in NoInteractiveDecisions passed CanExecuteWithoutApproval")
	}
	if _, execErr := registry.ExecuteCallRecoverable(noInteractCtx, highRiskCall); execErr == nil {
		t.Fatal("expected unapproved high-risk command in NoInteractiveDecisions to fail")
	}

	// 5. command_status referencing missing/foreign command ID -> false & denied.
	startedCmd, err := manager.Start(baseCtx, publictool.CommandRequest{Command: "sleep 10", Background: true}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	missingStatusCall := model.OutputFunctionCall{CallID: "p5", Name: "command_status", Arguments: `{"command_id":"missing-cmd","wait_ms":0}`}
	if registry.CanExecuteWithoutApproval(baseCtx, missingStatusCall) {
		t.Fatal("command_status for missing command passed CanExecuteWithoutApproval")
	}
	if res := registry.Run(baseCtx, missingStatusCall.Name, json.RawMessage(missingStatusCall.Arguments)); res.Err == nil {
		t.Fatal("expected command_status for missing command to fail")
	}
	validStatusCall := model.OutputFunctionCall{CallID: "p5ok", Name: "command_status", Arguments: `{"command_id":"` + startedCmd.Command.ID + `","wait_ms":0}`}
	if !registry.CanExecuteWithoutApproval(baseCtx, validStatusCall) {
		t.Fatal("command_status for owned background command should pass CanExecuteWithoutApproval")
	}
	_, _ = manager.Stop(baseCtx, identity.SessionID, startedCmd.Command.ID, identity.ExecutionID, identity.AgentID)

	// 6. Valid workspace read_file, Plan mode sandboxed read-only command, session-approved & plan-approved tools -> true.
	_ = registry.SetPermissionMode(PermissionModeWorkspace)
	if !registry.CanExecuteWithoutApproval(baseCtx, model.OutputFunctionCall{CallID: "ok1", Name: "read_file", Arguments: `{"path":"README.md"}`}) {
		t.Fatal("workspace read_file should pass CanExecuteWithoutApproval")
	}
	if runtime.GOOS != "windows" {
		if !registry.CanExecuteWithoutApproval(planCtx, model.OutputFunctionCall{CallID: "ok2", Name: "command", Arguments: `{"command":"git status"}`}) {
			t.Fatal("Plan mode read-only sandboxed command should pass CanExecuteWithoutApproval")
		}
	}

	// Register a network tool for session-approved & plan-approved checks, plus customPolicy check.
	if err := registry.Register(ToolRegistration{
		Tool: privateNamedTool{name: "net_parity"},
		Metadata: model.ToolMetadata{
			Category:        model.ToolCategory{Name: "custom", Description: "Custom"},
			PermissionClass: model.ToolPermissionNetwork,
			ReadOnly:        true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	netCall := model.OutputFunctionCall{CallID: "ok3", Name: "net_parity", Arguments: `{}`}
	if registry.CanExecuteWithoutApproval(baseCtx, netCall) {
		t.Fatal("unapproved network tool in workspace mode should not pass CanExecuteWithoutApproval")
	}
	planAuthCtx := publictool.WithPlanAuthorization(baseCtx, publictool.PlanAuthorization{AllowedTools: []string{"net_parity"}})
	if !registry.CanExecuteWithoutApproval(planAuthCtx, netCall) {
		t.Fatal("plan-approved network tool should pass CanExecuteWithoutApproval")
	}
	fp := registry.executionFingerprint(privateNamedTool{name: "net_parity"}, PermissionModeWorkspace)
	sessStore := NewSessionApprovalStore([]publictool.SessionApproval{{Tool: "net_parity", Arguments: `{}`, Fingerprint: fp}})
	sessCtx := WithSessionApprovalStore(baseCtx, sessStore)
	if !registry.CanExecuteWithoutApproval(sessCtx, netCall) {
		t.Fatal("session-approved network tool should pass CanExecuteWithoutApproval")
	}

	// 7. customPolicy set -> always returns false.
	registry.SetPermissionPolicy(stubVisibilityPolicy{})
	if registry.CanExecuteWithoutApproval(baseCtx, model.OutputFunctionCall{CallID: "c1", Name: "read_file", Arguments: `{"path":"README.md"}`}) {
		t.Fatal("CanExecuteWithoutApproval must return false when customPermissionPolicy is set")
	}
}

type denyWithReasonPolicy struct {
	reason string
}

func (p denyWithReasonPolicy) Authorize(context.Context, publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	return publictool.PermissionVerdict{Decision: publictool.PermissionDeny, Reason: p.reason}, nil
}

func TestExecuteCallRecoverableBudgetsOversizedErrorsAndModelOutputsWithErrors(t *testing.T) {
	spillDir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", spillDir)

	hugeErr := errors.New(strings.Repeat("error-payload-line\n", 6000)) // ~114 KB
	hugeBody := strings.Repeat("output-payload-line\n", 5000)          // ~100 KB
	imagePart := model.InputImage{ImageURL: "data:image/png;base64,AAAA", Detail: "auto"}
	modelOut := model.NewToolOutputParts(model.InputText{Text: hugeBody}, imagePart)

	registry, err := NewRegistry(
		ToolRegistration{
			Tool:     staticResultTool{name: "pure_huge_err", result: Result{Err: hugeErr}},
			Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		},
		ToolRegistration{
			Tool:     staticResultTool{name: "both_huge", result: Result{Output: hugeBody, Err: hugeErr}},
			Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		},
		ToolRegistration{
			Tool:     staticResultTool{name: "model_with_err", result: Result{ModelOutput: &modelOut, Err: hugeErr}},
			Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(PermissionModeFullAccess)

	var events []ToolEvent
	registry.SetToolEventObserver(func(ev ToolEvent) {
		if !ev.Started {
			events = append(events, ev)
		}
	})

	notifications := 0
	baseCtx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: "err-budget-sess", InvocationID: "inv-1"})
	baseCtx = publictool.WithOutputObserver(baseCtx, func(int) { notifications++ })

	// 1. Pure error > 64 KB is budgeted, spilled to session subdir, starts with Error:, sets Details.Truncated.
	pureOut, err := registry.ExecuteCallRecoverable(baseCtx, model.OutputFunctionCall{CallID: "e1", Name: "pure_huge_err", Arguments: `{}`})
	if err != nil || pureOut.Output.Text == nil {
		t.Fatalf("pure_huge_err = %#v, err=%v", pureOut, err)
	}
	if !strings.HasPrefix(*pureOut.Output.Text, "Error: ") || !strings.Contains(*pureOut.Output.Text, "Warning: truncated output") {
		t.Fatalf("pure_huge_err missing Error prefix or notice")
	}
	if len(*pureOut.Output.Text) > defaultOutputLimit.maxBytes+512 || notifications != 1 {
		t.Fatalf("pure_huge_err len=%d notifications=%d", len(*pureOut.Output.Text), notifications)
	}
	if len(events) != 1 || events[0].Details == nil || !events[0].Details.Truncated {
		t.Fatalf("expected Details.Truncated=true for pure_huge_err, got %#v", events)
	}

	// 2. Output + Error both > 64 KB stay within budget and preserve Error marker.
	notifications = 0
	bothOut, err := registry.ExecuteCallRecoverable(publictool.WithInvocationID(baseCtx, "inv-2"), model.OutputFunctionCall{CallID: "e2", Name: "both_huge", Arguments: `{}`})
	if err != nil || bothOut.Output.Text == nil {
		t.Fatalf("both_huge = %#v, err=%v", bothOut, err)
	}
	if !strings.Contains(*bothOut.Output.Text, "Warning: truncated output") || !strings.Contains(*bothOut.Output.Text, "\nError: ") {
		t.Fatalf("both_huge missing notice or Error marker")
	}
	if len(*bothOut.Output.Text) > defaultOutputLimit.maxBytes+512 || notifications != 1 {
		t.Fatalf("both_huge len=%d notifications=%d", len(*bothOut.Output.Text), notifications)
	}

	// 3. ModelOutput with image + huge Error keeps image part and caps text within 64 KB (+ notice).
	notifications = 0
	moOut, err := registry.ExecuteCallRecoverable(publictool.WithInvocationID(baseCtx, "inv-3"), model.OutputFunctionCall{CallID: "e3", Name: "model_with_err", Arguments: `{}`})
	if err != nil || len(moOut.Output.Parts) != 2 {
		t.Fatalf("model_with_err = %#v, err=%v", moOut, err)
	}
	textPart, ok := moOut.Output.Parts[0].(model.InputText)
	if !ok || !strings.Contains(textPart.Text, "\nError: ") || len(textPart.Text) > defaultOutputLimit.maxBytes+512 {
		t.Fatalf("model_with_err textPart invalid: ok=%v len=%d", ok, len(textPart.Text))
	}
	if gotImg, ok := moOut.Output.Parts[1].(model.InputImage); !ok || gotImg != imagePart {
		t.Fatalf("model_with_err lost image part: %#v", moOut.Output.Parts[1])
	}

	// 4. Oversized permission denial error is also budgeted through ExecuteCallRecoverable.
	registry.SetPermissionPolicy(denyWithReasonPolicy{reason: hugeErr.Error()})
	permOut, err := registry.ExecuteCallRecoverable(publictool.WithInvocationID(baseCtx, "inv-4"), model.OutputFunctionCall{CallID: "e4", Name: "pure_huge_err", Arguments: `{}`})
	if err != nil || permOut.Output.Text == nil {
		t.Fatalf("permission deny oversized err = %#v, err=%v", permOut, err)
	}
	if !strings.HasPrefix(*permOut.Output.Text, "Error: ") || !strings.Contains(*permOut.Output.Text, "Warning: truncated output") || len(*permOut.Output.Text) > defaultOutputLimit.maxBytes+512 {
		t.Fatalf("permission deny oversized err was not properly budgeted: len=%d", len(*permOut.Output.Text))
	}
}

func TestManagedCommandAndControlBudgetOversizedError(t *testing.T) {
	spillDir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", spillDir)

	out60KB := strings.Repeat("cmd-out-line\n", 4600) // ~59.8 KB
	err100KB := strings.Repeat("cmd-err-line\n", 8000) // ~104 KB

	store := &parityCommandStore{records: map[string]commandruntime.Record{}}
	execFunc := funcCommandExecutor(func(ctx context.Context, req publictool.CommandRequest) (publictool.CommandResult, error) {
		if req.Background {
			<-ctx.Done()
			return publictool.CommandResult{Output: out60KB}, errors.New(err100KB)
		}
		return publictool.CommandResult{Output: out60KB}, errors.New(err100KB)
	})
	manager, err := commandruntime.New(context.Background(), store, execFunc, publictool.CommandOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.OpenScope("mgr-exec", context.Background()); err != nil {
		_ = manager.Close(context.Background())
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = manager.Close(ctx)
	}()

	registry, err := NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeFullAccess)
	if err := registry.SetCommandManager(manager); err != nil {
		t.Fatal(err)
	}

	var events []ToolEvent
	registry.SetToolEventObserver(func(ev ToolEvent) {
		if !ev.Started {
			events = append(events, ev)
		}
	})

	identity := publictool.CallIdentity{SessionID: "mgr-sess", ExecutionID: "mgr-exec", AgentID: "lead", InvocationID: "mgr-inv-1"}
	baseCtx := publictool.WithCallIdentity(model.WithAgentID(context.Background(), "lead"), identity)

	verifyBudgetedJSON := func(t *testing.T, raw string, ev ToolEvent) {
		t.Helper()
		var parsed publictool.CommandOutput
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("invalid CommandOutput JSON: %v\nraw=%q", err, raw)
		}
		if len(parsed.Output)+len(parsed.Error) > commandOutputMaxBytes+1024 {
			t.Fatalf("unwrapped CommandOutput output+error too large: %d bytes", len(parsed.Output)+len(parsed.Error))
		}
		if !strings.Contains(parsed.Error, "Warning: truncated output") {
			t.Fatalf("CommandOutput.Error missing truncation notice: %q", parsed.Error)
		}
		marker := "Full output: "
		idx := strings.Index(parsed.Error, marker)
		if idx < 0 {
			t.Fatalf("CommandOutput.Error missing spill link: %q", parsed.Error)
		}
		spillPath := strings.TrimSuffix(parsed.Error[idx+len(marker):], "]")
		if !strings.HasPrefix(spillPath, filepath.Join(spillDir, sessionOutputSubdir("mgr-sess"))) {
			t.Fatalf("spill path %q not inside session spill subdir", spillPath)
		}
		spilled, err := os.ReadFile(spillPath)
		if err != nil || string(spilled) != err100KB {
			t.Fatalf("spilled error len=%d, want %d, err=%v", len(spilled), len(err100KB), err)
		}
		if ev.Details == nil || !ev.Details.Truncated || ev.Details.Command == nil || ev.Details.Command.Error != err100KB {
			t.Fatalf("expected Details.Truncated=true and untruncated Details.Command.Error, got %#v", ev.Details)
		}
	}

	// 1. Managed command (foreground) returning 60 KB output + 104 KB error.
	notifications := 0
	cmdCtx := publictool.WithOutputObserver(baseCtx, func(int) { notifications++ })
	cmdOut, err := registry.ExecuteCallRecoverable(cmdCtx, model.OutputFunctionCall{
		CallID: "mc1", Name: "command", Arguments: `{"command":"fail fg","yield_time_ms":5000}`,
	})
	if err != nil || cmdOut.Output.Text == nil {
		t.Fatalf("managed command = %#v, err=%v", cmdOut, err)
	}
	if notifications != 1 {
		t.Fatalf("managed command notifications = %d, want 1; out=%q", notifications, *cmdOut.Output.Text)
	}
	var fgParsed publictool.CommandOutput
	_ = json.Unmarshal([]byte(*cmdOut.Output.Text), &fgParsed)
	verifyBudgetedJSON(t, *cmdOut.Output.Text, events[len(events)-1])

	// 2. command_status on the completed command with oversized Error.
	notifications = 0
	statusCtx := publictool.WithOutputObserver(publictool.WithInvocationID(baseCtx, "mgr-inv-status"), func(int) { notifications++ })
	statusArgs, _ := json.Marshal(map[string]any{"command_id": fgParsed.Command.ID, "wait_ms": 0})
	statusOut, err := registry.ExecuteCallRecoverable(statusCtx, model.OutputFunctionCall{
		CallID: "mc2", Name: "command_status", Arguments: string(statusArgs),
	})
	if err != nil || statusOut.Output.Text == nil {
		t.Fatalf("command_status = %#v, err=%v", statusOut, err)
	}
	if notifications != 1 {
		t.Fatalf("command_status notifications = %d, want 1", notifications)
	}
	verifyBudgetedJSON(t, *statusOut.Output.Text, events[len(events)-1])

	// 3. command_stop on a background command whose stop failure returns oversized Error.
	bgStarted, err := manager.Start(baseCtx, publictool.CommandRequest{Command: "bg service", Background: true}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	notifications = 0
	stopCtx := publictool.WithOutputObserver(publictool.WithInvocationID(baseCtx, "mgr-inv-stop"), func(int) { notifications++ })
	stopArgs, _ := json.Marshal(map[string]any{"command_id": bgStarted.Command.ID})
	stopOut, err := registry.ExecuteCallRecoverable(stopCtx, model.OutputFunctionCall{
		CallID: "mc3", Name: "command_stop", Arguments: string(stopArgs),
	})
	if err != nil || stopOut.Output.Text == nil {
		t.Fatalf("command_stop = %#v, err=%v", stopOut, err)
	}
	if notifications != 1 {
		t.Fatalf("command_stop notifications = %d, want 1", notifications)
	}
	verifyBudgetedJSON(t, *stopOut.Output.Text, events[len(events)-1])
}
