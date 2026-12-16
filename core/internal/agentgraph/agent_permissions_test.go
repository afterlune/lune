package agentgraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	commandruntime "github.com/afterlune/lune/core/internal/command"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint"
	"github.com/afterlune/luneGraph/checkpoint/memory"
)

func TestPlanModeCheckpointRoundTrips(t *testing.T) {
	codec := checkpoint.JSON[State]{}
	state, err := codec.Unmarshal([]byte(`{"plan_mode":true,"task_settings_version":5,"goal":"create a plan"}`))
	if err != nil {
		t.Fatalf("decode plan checkpoint: %v", err)
	}
	if !state.PlanMode || state.TaskSettingsVersion != 5 || state.Goal != "create a plan" {
		t.Fatalf("decoded plan checkpoint = %#v", state)
	}
	encoded, err := codec.Append(nil, state)
	if err != nil {
		t.Fatalf("encode checkpoint: %v", err)
	}
	if !bytes.Contains(encoded, []byte(`"plan_mode":true`)) {
		t.Fatalf("checkpoint lost PlanMode: %s", encoded)
	}
}

func TestToolVisibilityFollowsPermissionMode(t *testing.T) {
	customRead := &namedRecordingTool{name: "custom_read"}
	customWrite := &namedRecordingTool{name: "custom_write"}
	networkRead := &namedRecordingTool{name: "network_lookup"}
	unclassifiedRead := &namedRecordingTool{name: "unclassified_read"}
	registry, err := tool.NewRegistry(
		toolRegistration(customRead, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
		toolRegistration(customWrite, model.ToolCategory{}, model.ToolPermissionWorkspaceWrite, false),
		toolRegistration(networkRead, model.ToolCategory{}, model.ToolPermissionNetwork, true),
		toolRegistration(unclassifiedRead, model.ToolCategory{}, "future-class", true),
	)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := NewWithOptions(&scriptedRequester{}, registry, AgentOptions{
		ToolVisibleForMode: registry.ToolVisibleForMode,
		ToolReadOnly: func(name string) bool {
			metadata, ok := registry.ToolMetadata(name)
			return ok && metadata.ReadOnly
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	definitions, _, err := agent.visibleTools(context.Background(), State{AgentID: "lead"}, "")
	if err != nil {
		t.Fatal(err)
	}
	visible := map[string]bool{}
	for _, definition := range definitions {
		if function, ok := definition.(model.FunctionTool); ok {
			visible[function.Name] = true
		}
	}
	for _, name := range []string{"custom_read", "unclassified_read"} {
		if !visible[name] {
			t.Errorf("read-only mode did not expose usable tool %q", name)
		}
	}
	if visible["custom_write"] {
		t.Errorf("read-only mode exposed denied tool %q", "custom_write")
	}
	if err := registry.SetPermissionMode(tool.PermissionModeAuto); err != nil {
		t.Fatal(err)
	}
	definitions, _, err = agent.visibleTools(context.Background(), State{AgentID: "lead"}, "")
	if err != nil {
		t.Fatal(err)
	}
	visible = map[string]bool{}
	for _, definition := range definitions {
		if function, ok := definition.(model.FunctionTool); ok {
			visible[function.Name] = true
		}
	}
	for _, name := range []string{"custom_write", "unclassified_read"} {
		if !visible[name] {
			t.Errorf("ask mode did not expose approval-gated tool %q", name)
		}
	}
	definitions, _, err = agent.visibleTools(context.Background(), State{AgentID: "lead", PlanMode: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	visible = map[string]bool{}
	for _, definition := range definitions {
		if function, ok := definition.(model.FunctionTool); ok {
			visible[function.Name] = true
		}
	}
	for _, name := range []string{"custom_read", "network_lookup", "custom_write", "unclassified_read"} {
		if !visible[name] {
			t.Errorf("Plan mode under auto permission hid %q", name)
		}
	}
}

func TestPlanModeFollowsActivePermissionModeMatrix(t *testing.T) {
	for _, tc := range []struct {
		mode                 tool.PermissionMode
		approvals, reviews   int
		writeCalls, cmdCalls int
	}{
		{mode: tool.PermissionModeReadOnly, approvals: 0, writeCalls: 0, cmdCalls: 0},
		{mode: tool.PermissionModeWorkspace, approvals: 3, writeCalls: 1, cmdCalls: 1},
		{mode: tool.PermissionModeAuto, reviews: 3, writeCalls: 1, cmdCalls: 1},
		{mode: tool.PermissionModeFullAccess, writeCalls: 1, cmdCalls: 1},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			workspace, external := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "local.txt"), []byte("inside marker"), 0o600); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(external, "outside.txt")
			if err := os.WriteFile(outside, []byte("outside marker"), 0o600); err != nil {
				t.Fatal(err)
			}
			registry, err := tool.NewDefaultRegistry(workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer registry.Close()
			if err := registry.SetPermissionMode(tc.mode); err != nil {
				t.Fatal(err)
			}
			network := &namedRecordingTool{name: "network_read"}
			write := &namedRecordingTool{name: "mutate"}
			command := &namedRecordingTool{name: "run_command"}
			for _, registration := range []tool.ToolRegistration{
				{Tool: network, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "web", Description: "Search the web and fetch pages."}, PermissionClass: model.ToolPermissionNetwork, ReadOnly: true, AlwaysVisible: true}},
				{Tool: write, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}, PermissionClass: model.ToolPermissionWorkspaceWrite, AlwaysVisible: true}},
				{Tool: command, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "command", Description: "Run workspace commands."}, PermissionClass: model.ToolPermissionCommand, AlwaysVisible: true}},
			} {
				if err := registry.Register(registration); err != nil {
					t.Fatal(err)
				}
			}
			approvals, reviews := 0, 0
			registry.SetPermissionApprovalHandler(func(context.Context, tool.PermissionRequest) bool { approvals++; return true })
			registry.SetPermissionAutoReviewHandler(func(context.Context, tool.PermissionRequest) (tool.AutoReviewResult, error) {
				reviews++
				return tool.AutoReviewResult{Decision: tool.AutoReviewApprove}, nil
			})
			localArgs, _ := json.Marshal(map[string]string{"path": "local.txt"})
			externalArgs, _ := json.Marshal(map[string]string{"path": outside})
			response := fmt.Sprintf(`{"status":"completed","output":[{"type":"function_call","call_id":"local","name":"read_file","arguments":%q},{"type":"function_call","call_id":"outside","name":"read_file","arguments":%q},{"type":"function_call","call_id":"network","name":"network_read","arguments":"{}"},{"type":"function_call","call_id":"write","name":"mutate","arguments":"{}"},{"type":"function_call","call_id":"command","name":"run_command","arguments":"{}"}]}`, string(localArgs), string(externalArgs))
			requester := &scriptedRequester{responses: []*model.Response{mustDecodeResponse(t, response), mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)}}
			agent, err := NewWithOptions(requester, registry, AgentOptions{
				ToolVisibleForMode: registry.ToolVisibleForMode,
				ToolReadOnly:       func(name string) bool { metadata, ok := registry.ToolMetadata(name); return ok && metadata.ReadOnly },
			})
			if err != nil {
				t.Fatal(err)
			}
			store, err := memory.New[State](graph.JSONClone[State])
			if err != nil {
				t.Fatal(err)
			}
			_, result, err := agent.Start(context.Background(), "plan-permission-matrix", nil, model.NewResponseInputText("inspect"), TaskOptions{PlanMode: true, PermissionOverride: string(tc.mode)}, store, graph.Options{})
			if err != nil || result.Status != graph.StatusCompleted {
				t.Fatalf("result=%#v err=%v", result, err)
			}
			if len(requester.requests) != 2 {
				t.Fatalf("requests=%d", len(requester.requests))
			}
			followup, err := json.Marshal(requester.requests[1])
			if err != nil {
				t.Fatal(err)
			}
			for _, marker := range []string{"inside marker", "outside marker", "network_read completed"} {
				if marker == "network_read completed" && tc.mode == tool.PermissionModeReadOnly {
					continue
				}
				if !strings.Contains(string(followup), marker) {
					t.Errorf("missing %q in follow-up: %s", marker, followup)
				}
			}
			if approvals != tc.approvals || reviews != tc.reviews || (network.calls == 1) != (tc.mode != tool.PermissionModeReadOnly) || write.calls != tc.writeCalls || command.calls != tc.cmdCalls {
				t.Fatalf("approvals=%d reviews=%d network=%d writes=%d commands=%d", approvals, reviews, network.calls, write.calls, command.calls)
			}
		})
	}
}

func TestPlanStaleVisibleToolsFollowPermissionMode(t *testing.T) {
	for _, team := range []bool{false, true} {
		t.Run(fmt.Sprintf("team=%t", team), func(t *testing.T) {
			write := &namedRecordingTool{name: "mutate"}
			registry, err := tool.NewRegistry(toolRegistration(write, model.ToolCategory{}, model.ToolPermissionWorkspaceWrite, false))
			if err != nil {
				t.Fatal(err)
			}
			// Under read-only permissions, stale visible mutating tools are still blocked even during Plan mode.
			if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
				t.Fatal(err)
			}
			agent, err := NewWithOptions(&scriptedRequester{}, registry, AgentOptions{ToolReadOnly: func(name string) bool { metadata, ok := registry.ToolMetadata(name); return ok && metadata.ReadOnly }})
			if err != nil {
				t.Fatal(err)
			}
			state := State{PlanMode: true, TeamBranch: team, VisibleTools: []string{"mutate"}, PendingCalls: []model.OutputFunctionCall{{Name: "mutate", CallID: "write", Arguments: `{}`}}}
			if _, err := agent.executeTool(context.Background(), graph.CallInfo{}, state); err != nil {
				t.Fatal(err)
			}
			if write.calls != 0 {
				t.Fatal("stale visible tool bypassed read-only permission mode")
			}

			// Under full-access permissions, Plan mode still blocks workspace-write execution.
			if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
				t.Fatal(err)
			}
			if _, err := agent.executeTool(context.Background(), graph.CallInfo{}, state); err != nil {
				t.Fatal(err)
			}
			if write.calls != 1 {
				t.Fatalf("full-access + Plan mode write calls = %d, want 1", write.calls)
			}
		})
	}
}

func TestPlanReadsFollowPermissionChangesDuringTask(t *testing.T) {
	network := &namedRecordingTool{name: "network_read"}
	registry, err := tool.NewRegistry(toolRegistration(network, model.ToolCategory{}, model.ToolPermissionNetwork, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	approvals := 0
	registry.SetPermissionApprovalHandler(func(context.Context, tool.PermissionRequest) bool {
		approvals++
		return true
	})
	agent, err := NewWithOptions(&scriptedRequester{}, registry, AgentOptions{
		ToolReadOnly: func(name string) bool {
			metadata, ok := registry.ToolMetadata(name)
			return ok && metadata.ReadOnly
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	state := State{PlanMode: true, VisibleTools: []string{"network_read"}, PendingCalls: []model.OutputFunctionCall{{Name: "network_read", CallID: "network", Arguments: `{}`}}}
	if _, err := agent.executeTool(context.Background(), graph.CallInfo{}, state); err != nil {
		t.Fatal(err)
	}
	if network.calls != 1 || approvals != 0 {
		t.Fatalf("full-access Plan read calls=%d approvals=%d", network.calls, approvals)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.executeTool(context.Background(), graph.CallInfo{}, state); err != nil {
		t.Fatal(err)
	}
	if network.calls != 2 || approvals != 1 {
		t.Fatalf("workspace Plan read calls=%d approvals=%d, want 2 and 1", network.calls, approvals)
	}
}

func TestReadOnlyPermissionExposesExplorationToolsAndBlocksWrites(t *testing.T) {
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "src", "main.go"), []byte("package main\n// target\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	registry, err := tool.NewDefaultRegistry(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"select_1","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"list_1","name":"list_dir","arguments":"{}"},{"type":"function_call","call_id":"glob_1","name":"glob","arguments":"{\"pattern\":\"**/*.go\"}"},{"type":"function_call","call_id":"grep_1","name":"grep","arguments":"{\"pattern\":\"target\"}"},{"type":"function_call","call_id":"write_1","name":"write_file","arguments":"{\"path\":\"blocked.txt\",\"content\":\"no\"}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"plan ready"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{ToolVisible: registry.ToolVisible})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	input, err := model.NewResponseInput("inspect the repository")
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.New[State](graph.JSONClone[State])
	if err != nil {
		t.Fatal(err)
	}
	_, result, err := agent.Start(context.Background(), "readonly-exploration-tools", nil, input, TaskOptions{}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if result.Status != graph.StatusCompleted || len(requester.requests) != 3 {
		t.Fatalf("result = %#v, model requests = %d", result, len(requester.requests))
	}

	visible := map[string]bool{}
	for _, definition := range requester.requests[1].Tools {
		if function, ok := definition.(model.FunctionTool); ok {
			visible[function.Name] = true
		}
	}
	for _, name := range []string{"list_dir", "glob", "grep", "read_file"} {
		if !visible[name] {
			t.Errorf("read-only mode did not expose %q: %#v", name, visible)
		}
	}
	for _, name := range []string{"write_file", "edit_file"} {
		if visible[name] {
			t.Errorf("read-only mode exposed denied tool %q", name)
		}
	}
	if !visible["command"] {
		t.Errorf("read-only mode should expose sandboxed command: %#v", visible)
	}
	if _, err := os.Stat(filepath.Join(workspace, "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("blocked write created a file: %v", err)
	}
	encoded, err := json.Marshal(requester.requests[2].Input)
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{"src", "src/main.go", "src/main.go:2:// target", "disabled by the current permission mode"} {
		if !strings.Contains(string(encoded), output) {
			t.Errorf("tool output %q missing from history: %s", output, encoded)
		}
	}
}

type availabilityTestTool struct {
	name      string
	available bool
	calls     int
}

func (t *availabilityTestTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:        t.name,
		Description: "Runtime-availability test tool.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (t *availabilityTestTool) Available(context.Context) bool {
	return t.available
}

func (t *availabilityTestTool) Run(context.Context, json.RawMessage) tool.Result {
	t.calls++
	return tool.Result{Output: t.name + " ok"}
}

type memoryCommandStore struct {
	mu      sync.Mutex
	records map[string][]byte
}

func (s *memoryCommandStore) SaveCommand(_ context.Context, r commandruntime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string][]byte{}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	s.records[r.Info.SessionID+"/"+r.Info.ID] = data
	return nil
}

func (s *memoryCommandStore) GetCommand(_ context.Context, sessionID, id string) (commandruntime.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var record commandruntime.Record
	data, ok := s.records[sessionID+"/"+id]
	if !ok {
		return record, errors.New("not found")
	}
	err := json.Unmarshal(data, &record)
	return record, err
}

func (s *memoryCommandStore) ListCommands(_ context.Context, sessionID, executionID string) ([]commandruntime.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var records []commandruntime.Record
	for _, data := range s.records {
		var r commandruntime.Record
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, err
		}
		if (sessionID == "" || r.Info.SessionID == sessionID) && (executionID == "" || r.Info.ExecutionID == executionID) {
			records = append(records, r)
		}
	}
	return records, nil
}

func (s *memoryCommandStore) InterruptCommands(context.Context) error { return nil }

type stubCommandExecutor struct {
	started chan struct{}
	release chan struct{}
}

func (e *stubCommandExecutor) Execute(ctx context.Context, _ publictool.CommandRequest) (publictool.CommandResult, error) {
	if e.started != nil {
		select {
		case <-e.started:
		default:
			close(e.started)
		}
	}
	select {
	case <-ctx.Done():
		return publictool.CommandResult{Output: "stopped"}, ctx.Err()
	case <-e.release:
		return publictool.CommandResult{Output: "done"}, nil
	}
}

func TestAgentPermissionAndPlanMatrix(t *testing.T) {
	for _, mode := range tool.PermissionModes() {
		for _, planMode := range []bool{false, true} {
			name := string(mode)
			if planMode {
				name += "+plan"
			}
			t.Run(name, func(t *testing.T) {
				read := &namedRecordingTool{name: "read_file"}
				write := &namedRecordingTool{name: "write_file"}
				cmd := &namedRecordingTool{name: "command"}
				cmdStop := &namedRecordingTool{name: "command_stop"}
				net := &namedRecordingTool{name: "web_fetch"}
				unclassRO := &namedRecordingTool{name: "unclass_ro"}
				unclassRW := &namedRecordingTool{name: "unclass_rw"}

				filesCat := model.ToolCategory{Name: "files", Description: "Files"}
				cmdCat := model.ToolCategory{Name: "command", Description: "Commands"}
				webCat := model.ToolCategory{Name: "web", Description: "Web"}
				customCat := model.ToolCategory{Name: "custom", Description: "Custom"}

				registry, err := tool.NewRegistry(
					tool.ToolRegistration{Tool: read, Metadata: model.ToolMetadata{Category: filesCat, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true}},
					tool.ToolRegistration{Tool: write, Metadata: model.ToolMetadata{Category: filesCat, PermissionClass: model.ToolPermissionWorkspaceWrite, AlwaysVisible: true}},
					tool.ToolRegistration{Tool: cmd, Metadata: model.ToolMetadata{Category: cmdCat, PermissionClass: model.ToolPermissionCommand, AlwaysVisible: true}},
					tool.ToolRegistration{Tool: cmdStop, Metadata: model.ToolMetadata{Category: cmdCat, PermissionClass: model.ToolPermissionCommand}},
					tool.ToolRegistration{Tool: net, Metadata: model.ToolMetadata{Category: webCat, PermissionClass: model.ToolPermissionNetwork, ReadOnly: true, AlwaysVisible: true}},
					tool.ToolRegistration{Tool: unclassRO, Metadata: model.ToolMetadata{Category: customCat, ReadOnly: true, AlwaysVisible: true}},
					tool.ToolRegistration{Tool: unclassRW, Metadata: model.ToolMetadata{Category: customCat, AlwaysVisible: true}},
				)
				if err != nil {
					t.Fatal(err)
				}
				if err := registry.SetPermissionMode(mode); err != nil {
					t.Fatal(err)
				}
				registry.SetPermissionApprovalHandler(func(context.Context, tool.PermissionRequest) bool { return true })
				registry.SetPermissionAutoReviewHandler(func(context.Context, tool.PermissionRequest) (tool.AutoReviewResult, error) {
					return tool.AutoReviewResult{Decision: tool.AutoReviewApprove}, nil
				})

				requester := &scriptedRequester{responses: []*model.Response{
					mustDecodeResponse(t, `{"status":"completed","output":[
						{"type":"function_call","call_id":"c1","name":"read_file","arguments":"{}"},
						{"type":"function_call","call_id":"c2","name":"write_file","arguments":"{}"},
						{"type":"function_call","call_id":"c3","name":"command","arguments":"{}"},
						{"type":"function_call","call_id":"c4","name":"command_stop","arguments":"{}"},
						{"type":"function_call","call_id":"c5","name":"web_fetch","arguments":"{}"},
						{"type":"function_call","call_id":"c6","name":"unclass_ro","arguments":"{}"},
						{"type":"function_call","call_id":"c7","name":"unclass_rw","arguments":"{}"}
					]}`),
					teamTextResponse("done"),
				}}
				agent, err := NewWithOptions(requester, registry, AgentOptions{
					CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
				})
				if err != nil {
					t.Fatal(err)
				}
				store, _ := memory.New[State](graph.JSONClone[State])
				_, result, err := agent.Start(context.Background(), "matrix", nil, model.NewResponseInputText("run"), TaskOptions{PlanMode: planMode}, store, graph.Options{})
				if err != nil || result.Status != graph.StatusCompleted {
					t.Fatalf("status=%v err=%v", result.Status, err)
				}

				visible := map[string]bool{}
				for _, def := range requester.requests[0].Tools {
					if fn, ok := def.(model.FunctionTool); ok {
						visible[fn.Name] = true
					}
				}
				wantWriteVisible := mode != tool.PermissionModeReadOnly
				wantWriteExecuted := wantWriteVisible
				wantCmdVisible := mode != tool.PermissionModeReadOnly
				wantCmdExecuted := wantCmdVisible
				wantUnclassRW := true
				if visible["write_file"] != wantWriteVisible || visible["command"] != wantCmdVisible {
					t.Fatalf("visibility mismatch: write=%v (want %v) command=%v (want %v)", visible["write_file"], wantWriteVisible, visible["command"], wantCmdVisible)
				}
				if visible["unclass_rw"] != wantUnclassRW || !visible["read_file"] || visible["web_fetch"] != wantWriteVisible || !visible["unclass_ro"] {
					t.Fatalf("unexpected visibility: %+v", visible)
				}
				if (write.calls == 1) != wantWriteExecuted || (cmd.calls == 1) != wantCmdExecuted || (cmdStop.calls == 1) != wantCmdExecuted {
					t.Fatalf("calls mismatch: write=%d (wantExec=%v) cmd=%d stop=%d (wantCmd=%v)", write.calls, wantWriteExecuted, cmd.calls, cmdStop.calls, wantCmdExecuted)
				}
				if (unclassRW.calls == 1) != wantUnclassRW || read.calls != 1 || (net.calls == 1) != wantWriteVisible || unclassRO.calls != 1 {
					t.Fatalf("calls mismatch: read=%d net=%d uRO=%d uRW=%d", read.calls, net.calls, unclassRO.calls, unclassRW.calls)
				}
			})
		}
	}
}

func TestAgentSameNameOverrideFollowsMetadata(t *testing.T) {
	// 1. Custom startup tool named "command" with ReadOnly + WorkspaceRead is allowed in Plan & read-only modes.
	readCmd := &namedRecordingTool{name: "command"}
	registry, err := tool.NewDefaultRegistry(t.TempDir(), tool.RegistryOptions{
		Tools: []tool.ToolRegistration{{
			Tool: readCmd,
			Metadata: model.ToolMetadata{
				Category:        model.ToolCategory{Name: "command", Description: "Read-only command tool."},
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
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"cmd","name":"command","arguments":"{}"}]}`),
		teamTextResponse("done"),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	_, res, err := agent.Start(context.Background(), "custom-cmd", nil, model.NewResponseInputText("run"), TaskOptions{PlanMode: true}, store, graph.Options{})
	if err != nil || res.Status != graph.StatusCompleted || readCmd.calls != 1 {
		t.Fatalf("read-only custom command failed: status=%v err=%v calls=%d", res.Status, err, readCmd.calls)
	}

	// 2. MCP override on built-in "command" keeps built-in PermissionCommand and is blocked in read-only mode,
	// and also fails closed in Plan mode even under full-access because MCP overrides lack an OS read-only sandbox.
	mcpReg, err := tool.NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer mcpReg.Close()
	if err := mcpReg.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	mcpCmd := &namedRecordingTool{name: "command"}
	if err := mcpReg.ReplaceMCPGroup("srv", "mcp/1/srv", []tool.ToolRegistration{{
		Tool:     mcpCmd,
		Metadata: model.ToolMetadata{PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true},
	}}); err != nil {
		t.Fatal(err)
	}
	mcpAgent, err := NewWithOptions(&scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"cmd","name":"command","arguments":"{\"command\":\"echo hi\"}"}]}`),
		teamTextResponse("done"),
	}}, mcpReg, AgentOptions{
		CurrentPermissionMode: func() string { return string(mcpReg.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store2, _ := memory.New[State](graph.JSONClone[State])
	_, res2, err := mcpAgent.Start(context.Background(), "mcp-cmd", nil, model.NewResponseInputText("run"), TaskOptions{PlanMode: true}, store2, graph.Options{})
	if err != nil || res2.Status != graph.StatusCompleted || mcpCmd.calls != 0 {
		t.Fatalf("MCP command override bypassed read-only mode: status=%v err=%v calls=%d", res2.Status, err, mcpCmd.calls)
	}
	if err := mcpReg.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	mcpAgent2, err := NewWithOptions(&scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"cmd","name":"command","arguments":"{\"command\":\"echo hi\"}"}]}`),
		teamTextResponse("done"),
	}}, mcpReg, AgentOptions{
		CurrentPermissionMode: func() string { return string(mcpReg.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store3, _ := memory.New[State](graph.JSONClone[State])
	_, res3, err := mcpAgent2.Start(context.Background(), "mcp-cmd-fa", nil, model.NewResponseInputText("run"), TaskOptions{PlanMode: true}, store3, graph.Options{})
	if err != nil || res3.Status != graph.StatusCompleted || mcpCmd.calls != 1 {
		t.Fatalf("collaborative Plan failed to use full-access command: status=%v err=%v calls=%d", res3.Status, err, mcpCmd.calls)
	}
}

func TestDeferredToolsCannotBypassRestrictionsViaAutoDiscovery(t *testing.T) {
	deferredWrite := &namedRecordingTool{name: "deferred_write"}
	deferredCmd := &namedRecordingTool{name: "deferred_cmd"}
	deferredUnavail := &availabilityTestTool{name: "deferred_unavail", available: false}

	registry, err := tool.NewRegistry(
		tool.ToolRegistration{Tool: deferredWrite, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: model.ToolPermissionWorkspaceWrite}},
		tool.ToolRegistration{Tool: deferredCmd, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "command", Description: "Commands"}, PermissionClass: model.ToolPermissionCommand}},
		tool.ToolRegistration{Tool: deferredUnavail, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "runtime", Description: "Runtime"}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true}},
	)
	if err != nil {
		t.Fatal(err)
	}

	// Case A: read-only + Plan mode blocks deferred non-read-only tools and unavailable runtime tools from auto-discovery.
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	reqPlan := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[
			{"type":"function_call","call_id":"w1","name":"deferred_write","arguments":"{}"},
			{"type":"function_call","call_id":"u1","name":"deferred_unavail","arguments":"{}"}
		]}`),
		teamTextResponse("done"),
	}}
	agent, err := NewWithOptions(reqPlan, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	_, res, err := agent.Start(context.Background(), "defer-plan", nil, model.NewResponseInputText("go"), TaskOptions{PlanMode: true}, store, graph.Options{})
	if err != nil || res.Status != graph.StatusCompleted {
		t.Fatalf("status=%v err=%v", res, err)
	}
	if deferredWrite.calls != 0 || deferredUnavail.calls != 0 {
		t.Fatalf("blocked deferred tools ran: write=%d unavail=%d", deferredWrite.calls, deferredUnavail.calls)
	}
	encodedPlan, _ := json.Marshal(reqPlan.requests[1].Input)
	if !strings.Contains(string(encodedPlan), "disabled by the current permission mode") || !strings.Contains(string(encodedPlan), "currently unavailable") {
		t.Fatalf("unexpected permission/runtime errors: %s", encodedPlan)
	}
	if strings.Contains(string(encodedPlan), model.CategorySelectorName) {
		t.Fatalf("blocked deferred tools must not suggest select_tool_category: %s", encodedPlan)
	}

	// Case B: read-only mode blocks deferred command & write from auto-discovery.
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	reqRO := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"c1","name":"deferred_cmd","arguments":"{}"}]}`),
		teamTextResponse("done"),
	}}
	agentRO, err := NewWithOptions(reqRO, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	storeRO, _ := memory.New[State](graph.JSONClone[State])
	_, resRO, err := agentRO.Start(context.Background(), "defer-ro", nil, model.NewResponseInputText("go"), TaskOptions{}, storeRO, graph.Options{})
	if err != nil || resRO.Status != graph.StatusCompleted || deferredCmd.calls != 0 {
		t.Fatalf("status=%v err=%v calls=%d", resRO.Status, err, deferredCmd.calls)
	}
	encodedRO, _ := json.Marshal(reqRO.requests[1].Input)
	if !strings.Contains(string(encodedRO), "disabled by the current permission mode") || strings.Contains(string(encodedRO), model.CategorySelectorName) {
		t.Fatalf("unexpected read-only error: %s", encodedRO)
	}
}

func TestPausedApprovalAndHistoryCannotBypassTightenedRestrictions(t *testing.T) {
	cmdTool := &namedRecordingTool{name: "command"}
	registry, err := tool.NewRegistry(
		tool.ToolRegistration{
			Tool:     cmdTool,
			Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "command", Description: "Commands"}, PermissionClass: model.ToolPermissionCommand, AlwaysVisible: true},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"cmd-1","name":"command","arguments":"{}"}]}`),
		teamTextResponse("done"),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		DurableApproval:       true,
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	exec, waiting, err := agent.Start(context.Background(), "pause-tighten", nil, model.NewResponseInputText("run"), TaskOptions{}, store, graph.Options{})
	if err != nil || waiting.Status != graph.StatusWaiting {
		t.Fatalf("Start = %v, %v, want waiting", waiting.Status, err)
	}
	pending := exec.Pending()
	if len(pending) != 1 || pending[0].Continuation != ToolApprovalContinuation {
		t.Fatalf("pending = %+v", pending)
	}

	// Tighten permission mode to read-only before resolving approval with ApprovalAllowSession.
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(ToolApprovalResponse{Decision: publictool.ApprovalAllowSession})
	res, err := exec.Advance(context.Background(), []graph.ResumeInput{{
		InvocationID: pending[0].InvocationID, CallID: pending[0].CallID, Payload: payload,
	}}, graph.Options{})
	if err != nil || res.Status != graph.StatusCompleted {
		t.Fatalf("Advance = %v, %v", res.Status, err)
	}
	if cmdTool.calls != 0 {
		t.Fatalf("paused command bypassed tightened read-only mode: calls=%d", cmdTool.calls)
	}
	encoded, _ := json.Marshal(requester.requests[1].Input)
	if !strings.Contains(string(encoded), "disabled by the current permission mode") {
		t.Fatalf("expected permission-mode denial after resume, got: %s", encoded)
	}
}

func TestCommandControlVisibilityAndOwnershipInReadOnlyAndPlanModes(t *testing.T) {
	store := &memoryCommandStore{records: map[string][]byte{}}
	exec := &stubCommandExecutor{started: make(chan struct{}), release: make(chan struct{})}
	manager, err := commandruntime.New(context.Background(), store, exec, publictool.CommandOptions{Timeout: time.Minute, MaxConcurrent: 4}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = manager.Close(ctx)
	}()

	registry, err := tool.NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetCommandManager(manager); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}

	agent, err := NewWithOptions(&scriptedRequester{}, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}

	ownerCtx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID: "sess-a", ExecutionID: "exec-a", AgentID: "lead", InvocationID: "inv-1",
	})
	otherCtx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID: "sess-b", ExecutionID: "exec-b", AgentID: "lead", InvocationID: "inv-2",
	})

	// 1. Without any readable commands, command category is hidden in read-only mode (normal and Plan).
	for _, tc := range []struct {
		mode tool.PermissionMode
		plan bool
	}{
		{tool.PermissionModeReadOnly, false},
		{tool.PermissionModeReadOnly, true},
	} {
		if err := registry.SetPermissionMode(tc.mode); err != nil {
			t.Fatal(err)
		}
		cats := agent.visibleCategories(ownerCtx, State{AgentID: "lead", ExecutionID: "exec-a", PlanMode: tc.plan}, string(tc.mode), tc.plan)
		for _, cat := range cats {
			if cat.Name == "command" {
				t.Fatalf("mode=%s plan=%t advertised empty command category without readable commands", tc.mode, tc.plan)
			}
		}
	}

	// 2. Start a background command in sess-a.
	if err := manager.OpenScope("exec-a", context.Background()); err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(ownerCtx, publictool.CommandRequest{Command: "bg", Workspace: t.TempDir(), Background: true}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-exec.started:
	case <-time.After(2 * time.Second):
		t.Fatal("command did not start")
	}

	// 3. In read-only (normal and Plan), sess-a sees ONLY command_status (not command_stop or command),
	// while sess-b still sees no command category.
	for _, tc := range []struct {
		mode tool.PermissionMode
		plan bool
	}{
		{tool.PermissionModeReadOnly, false},
		{tool.PermissionModeReadOnly, true},
	} {
		if err := registry.SetPermissionMode(tc.mode); err != nil {
			t.Fatal(err)
		}
		ownerCats, ownerDefs := agent.visibleCategoriesWithDefs(ownerCtx, State{AgentID: "lead", ExecutionID: "exec-a", PlanMode: tc.plan}, string(tc.mode), tc.plan)
		var foundCmdCat bool
		for _, c := range ownerCats {
			if c.Name == "command" {
				foundCmdCat = true
			}
		}
		if !foundCmdCat {
			t.Fatalf("mode=%s plan=%t hid command category when owner had active command", tc.mode, tc.plan)
		}
		if got := toolNames(ownerDefs["command"]); len(got) != 1 || got[0] != "command_status" {
			t.Fatalf("mode=%s plan=%t command category tools = %v, want [command_status]", tc.mode, tc.plan, got)
		}
		otherCats := agent.visibleCategories(otherCtx, State{AgentID: "lead", ExecutionID: "exec-b", PlanMode: tc.plan}, string(tc.mode), tc.plan)
		for _, c := range otherCats {
			if c.Name == "command" {
				t.Fatalf("mode=%s plan=%t leaked command category to other session", tc.mode, tc.plan)
			}
		}

		// Owner can call command_status; other session cannot even execute it with owner's command_id.
		statusArgs, _ := json.Marshal(map[string]any{"command_id": started.Command.ID, "wait_ms": 0})
		execCtx := tool.WithPlanMode(ownerCtx, tc.plan)
		if res := registry.Run(execCtx, "command_status", statusArgs); res.Err != nil {
			t.Fatalf("mode=%s plan=%t owner command_status failed: %v", tc.mode, tc.plan, res.Err)
		}
		if res := registry.Run(tool.WithPlanMode(otherCtx, tc.plan), "command_status", statusArgs); res.Err == nil {
			t.Fatalf("mode=%s plan=%t other session read owner command_status", tc.mode, tc.plan)
		}
		if res := registry.Run(execCtx, "command_stop", statusArgs); res.Err == nil {
			t.Fatalf("mode=%s plan=%t allowed command_stop", tc.mode, tc.plan)
		}
	}

	// Host cleanup continues to work regardless of read-only mode.
	if _, err := manager.Stop(context.Background(), "sess-a", started.Command.ID, "exec-a", "lead"); err != nil {
		t.Fatalf("host manager.Stop failed: %v", err)
	}
}

func TestToolAvailabilityErrorsAndCategorySelection(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	write := &namedRecordingTool{name: "write_file"}
	unavail := &availabilityTestTool{name: "runtime_tool", available: false}
	registry, err := tool.NewRegistry(
		tool.ToolRegistration{Tool: read, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true}},
		tool.ToolRegistration{Tool: write, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "files", Description: "Files"}, PermissionClass: model.ToolPermissionWorkspaceWrite}},
		tool.ToolRegistration{Tool: unavail, Metadata: model.ToolMetadata{Category: model.ToolCategory{Name: "runtime", Description: "Runtime"}, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	agent, err := NewWithOptions(&scriptedRequester{}, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Empty categories (files has only write_file deferred, which is denied in read-only;
	// runtime has only runtime_tool, which is unavailable at runtime) are omitted.
	if cats := agent.visibleCategories(context.Background(), State{AgentID: "lead"}, string(tool.PermissionModeReadOnly), false); len(cats) != 0 {
		t.Fatalf("expected no visible categories when all deferred members are unavailable, got %+v", cats)
	}

	// Requesting a forbidden tool explicitly via recordToolSelection must not claim it will be revealed.
	state := State{AgentID: "lead"}
	msg := agent.recordToolSelection(context.Background(), &state, string(tool.PermissionModeReadOnly), "files", []string{"write_file"})
	if strings.Contains(msg, "The next request reveals") {
		t.Fatalf("recordToolSelection claimed to reveal a denied tool: %q", msg)
	}

	// Verify the 5 distinct error messages.
	cases := []struct {
		status   tool.ToolAvailabilityStatus
		category string
		want     []string
		notWant  []string
	}{
		{tool.ToolAvailable, "files", []string{model.CategorySelectorName, "files"}, nil},
		{tool.ToolDeniedByPermissionMode, "", []string{"disabled by the current permission mode", "read-only"}, []string{model.CategorySelectorName}},
		{tool.ToolDeniedByPlanMode, "", []string{"disabled in Plan mode", "not read-only"}, []string{model.CategorySelectorName}},
		{tool.ToolUnavailableAtRuntime, "", []string{"currently unavailable"}, []string{model.CategorySelectorName}},
		{tool.ToolNotFound, "", []string{"does not exist"}, []string{model.CategorySelectorName}},
	}
	for _, tc := range cases {
		got := unavailableToolMessageForStatus("x_tool", tc.status, "read-only", tc.category)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("status=%v message=%q missing %q", tc.status, got, w)
			}
		}
		for _, nw := range tc.notWant {
			if strings.Contains(got, nw) {
				t.Errorf("status=%v message=%q unexpectedly contained %q", tc.status, got, nw)
			}
		}
	}
}
