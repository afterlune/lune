package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type localTestRegistry struct {
	mu          sync.RWMutex
	tools       map[string]publictool.Registration
	defaults    map[string]publictool.Registration
	groups      map[string][]string
	requireAuth bool
}

type testApprovalRequiredError struct {
	fingerprint string
}

func (e *testApprovalRequiredError) Error() string { return "approval required" }

type testPreapprovedKey struct{}
type testDurableKey struct{}

type testPreapproved struct {
	fingerprint string
}

type stubTool struct {
	def model.FunctionTool
	run func(context.Context, json.RawMessage) publictool.Result
}

func (s stubTool) Definition() model.FunctionTool { return s.def }
func (s stubTool) Run(ctx context.Context, args json.RawMessage) publictool.Result {
	return s.run(ctx, args)
}

func newLocalTestRegistry(t *testing.T, builtins ...publictool.Registration) *localTestRegistry {
	t.Helper()
	r := &localTestRegistry{
		tools:    make(map[string]publictool.Registration),
		defaults: make(map[string]publictool.Registration),
		groups:   make(map[string][]string),
	}
	for _, b := range builtins {
		name := b.Tool.Definition().Name
		r.tools[name] = b
		r.defaults[name] = b
	}
	return r
}

func testRegistry(t *testing.T) *localTestRegistry {
	return newLocalTestRegistry(t)
}

func replaceTestTools(registry *localTestRegistry) func(string, []publictool.Registration) error {
	return registry.ReplaceGroup
}

func (r *localTestRegistry) ReplaceGroup(source string, registrations []publictool.Registration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range r.groups[source] {
		delete(r.tools, name)
	}
	names := make([]string, 0, len(registrations))
	for _, reg := range registrations {
		name := reg.Tool.Definition().Name
		r.tools[name] = reg
		names = append(names, name)
	}
	if len(names) == 0 {
		delete(r.groups, source)
	} else {
		r.groups[source] = names
	}
	return nil
}

func (r *localTestRegistry) ReplaceOverrides(_, source string, registrations []publictool.Registration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range r.groups[source] {
		if orig, ok := r.defaults[name]; ok {
			r.tools[name] = orig
		} else {
			delete(r.tools, name)
		}
	}
	names := make([]string, 0, len(registrations))
	for _, reg := range registrations {
		name := reg.Tool.Definition().Name
		if !strings.HasPrefix(name, "mcp__") {
			orig, ok := r.defaults[name]
			if !ok {
				return fmt.Errorf("built-in tool %q is unavailable for MCP override", name)
			}
			for other, groupNames := range r.groups {
				if other != source && slices.Contains(groupNames, name) {
					return fmt.Errorf("built-in tool %q is already provided by another tool group", name)
				}
			}
			switch name {
			case "web_search", "web_fetch":
			default:
				origDef := orig.Tool.Definition()
				regDef := reg.Tool.Definition()
				regDef.Parameters = origDef.Parameters
				regDef.Strict = origDef.Strict
				inner := reg.Tool
				reg.Tool = stubTool{def: regDef, run: inner.Run}
			}
			// Preserve the overridden built-in tool's metadata (category, visibility, permission).
			reg.Metadata = orig.Metadata
		}
		r.tools[name] = reg
		names = append(names, name)
	}
	if len(names) == 0 {
		delete(r.groups, source)
	} else {
		r.groups[source] = names
	}
	return nil
}

func (r *localTestRegistry) Definitions() []any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]any, 0, len(r.tools))
	for _, reg := range r.tools {
		out = append(out, reg.Tool.Definition())
	}
	return out
}

func (r *localTestRegistry) DefinitionsForCategory(cat string) []any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []any
	for _, reg := range r.tools {
		if reg.Metadata.Category.Name == cat {
			out = append(out, reg.Tool.Definition())
		}
	}
	return out
}

func (r *localTestRegistry) Categories() []publictool.Category {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := make(map[string]publictool.Category)
	for _, reg := range r.tools {
		seen[reg.Metadata.Category.Name] = reg.Metadata.Category
	}
	keys := slices.Sorted(maps.Keys(seen))
	out := make([]publictool.Category, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}
	return out
}

func (r *localTestRegistry) ToolMetadata(name string) (publictool.Metadata, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	reg, ok := r.tools[name]
	return reg.Metadata, ok
}

func (r *localTestRegistry) Run(ctx context.Context, name string, args json.RawMessage) publictool.Result {
	r.mu.RLock()
	reg, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return publictool.Result{Err: fmt.Errorf("unknown tool: %s", name)}
	}
	if name == "read_file" {
		var in struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(args, &in) == nil && (strings.Contains(in.Path, "..") || filepath.IsAbs(in.Path)) {
			return publictool.Result{Err: fmt.Errorf("path %q escapes workspace", in.Path)}
		}
	}
	return reg.Tool.Run(ctx, args)
}

type testCallOutput struct {
	CallID         string
	Output         model.ToolOutput
	TranscriptOnly []model.ContentPart
}

func (r *localTestRegistry) ExecuteCall(ctx context.Context, call model.OutputFunctionCall) testCallOutput {
	res := r.Run(ctx, call.Name, json.RawMessage(call.Arguments))
	out := model.NewToolOutputText(res.Text())
	if res.ModelOutput != nil && res.Err == nil {
		out = *res.ModelOutput
	}
	return testCallOutput{CallID: call.CallID, Output: out, TranscriptOnly: res.TranscriptOnly}
}

func (r *localTestRegistry) ExecuteCallRecoverable(ctx context.Context, call model.OutputFunctionCall) (testCallOutput, error) {
	r.mu.RLock()
	reg, ok := r.tools[call.Name]
	r.mu.RUnlock()
	if !ok {
		return testCallOutput{}, fmt.Errorf("unknown tool: %s", call.Name)
	}
	if durable, _ := ctx.Value(testDurableKey{}).(bool); durable {
		fp := fmt.Sprintf("%s:%T:%s", call.Name, reg.Tool, reg.Tool.Definition().Description)
		pre, ok := ctx.Value(testPreapprovedKey{}).(testPreapproved)
		if !ok || pre.fingerprint != fp {
			return testCallOutput{}, &testApprovalRequiredError{fingerprint: fp}
		}
	}
	return r.ExecuteCall(ctx, call), nil
}

func defaultWebBuiltIns() []publictool.Registration {
	return []publictool.Registration{
		{
			Tool: stubTool{
				def: model.FunctionTool{Name: "web_search", Description: "Built-in search", Parameters: json.RawMessage(`{"type":"object"}`)},
				run: func(context.Context, json.RawMessage) publictool.Result {
					return publictool.Result{Output: "builtin search"}
				},
			},
			Metadata: publictool.Metadata{Category: publictool.Category{Name: "web"}, PermissionClass: publictool.PermissionNetwork, AlwaysVisible: true},
		},
		{
			Tool: stubTool{
				def: model.FunctionTool{Name: "web_fetch", Description: "Built-in fetch", Parameters: json.RawMessage(`{"type":"object"}`)},
				run: func(context.Context, json.RawMessage) publictool.Result {
					return publictool.Result{Output: "builtin fetch"}
				},
			},
			Metadata: publictool.Metadata{Category: publictool.Category{Name: "web"}, PermissionClass: publictool.PermissionNetwork, AlwaysVisible: true},
		},
	}
}

func defaultOverrideBuiltIns(workspace string) []publictool.Registration {
	return []publictool.Registration{
		{
			Tool: stubTool{
				def: model.FunctionTool{Name: "read_file", Description: "Built-in read_file", Parameters: json.RawMessage(`{"type":"object"}`)},
				run: func(_ context.Context, args json.RawMessage) publictool.Result {
					var in struct {
						Path string `json:"path"`
					}
					if err := json.Unmarshal(args, &in); err != nil {
						return publictool.Result{Err: err}
					}
					data, err := os.ReadFile(filepath.Join(workspace, in.Path))
					if err != nil {
						return publictool.Result{Err: err}
					}
					return publictool.Result{Output: string(data)}
				},
			},
			Metadata: publictool.Metadata{Category: publictool.Category{Name: "workspace"}, PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true},
		},
		{
			Tool: stubTool{
				def: model.FunctionTool{Name: "command", Description: "Built-in command", Parameters: json.RawMessage(`{"type":"object"}`)},
				run: func(context.Context, json.RawMessage) publictool.Result {
					return publictool.Result{Err: errors.New("stub")}
				},
			},
			Metadata: publictool.Metadata{Category: publictool.Category{Name: "workspace"}, PermissionClass: publictool.PermissionCommand},
		},
		{
			Tool: stubTool{
				def: model.FunctionTool{Name: "command_status", Description: "Built-in command_status", Parameters: json.RawMessage(`{"type":"object"}`)},
				run: func(context.Context, json.RawMessage) publictool.Result {
					return publictool.Result{Err: errors.New("stub")}
				},
			},
			Metadata: publictool.Metadata{Category: publictool.Category{Name: "workspace"}, PermissionClass: publictool.PermissionSessionControl, ReadOnly: true},
		},
		{
			Tool: stubTool{
				def: model.FunctionTool{Name: "command_stop", Description: "Built-in command_stop", Parameters: json.RawMessage(`{"type":"object"}`)},
				run: func(context.Context, json.RawMessage) publictool.Result {
					return publictool.Result{Err: errors.New("stub")}
				},
			},
			Metadata: publictool.Metadata{Category: publictool.Category{Name: "workspace"}, PermissionClass: publictool.PermissionSessionControl},
		},
	}
}
