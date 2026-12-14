package agentgraph

import (
	"context"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint/memory"
)

type permissionTestTeamExecutor struct {
	profiles   map[string]model.ModelProfile
	requesters map[string]Requester
	prepareFn  func(state State, assignment TeamAssignment) (State, error)
}

func (t *permissionTestTeamExecutor) Profiles() map[string]model.ModelProfile { return t.profiles }

func (t *permissionTestTeamExecutor) MaxParallelAgents() int { return 2 }

func (t *permissionTestTeamExecutor) PrepareBranch(_ context.Context, state State, assignment TeamAssignment, _ TaskOptions) (State, error) {
	profile := t.profiles[assignment.Model]
	state.ModelProfile, state.Provider, state.Model = assignment.Model, profile.Provider, profile.Model
	state.Protocol = "responses"
	state.TeamModel, state.TeamProvider = profile.Model, profile.Provider
	if t.prepareFn != nil {
		return t.prepareFn(state, assignment)
	}
	return state, nil
}

func (t *permissionTestTeamExecutor) Requester(_ context.Context, state State) (Requester, error) {
	if req, ok := t.requesters[state.AgentID]; ok {
		return req, nil
	}
	return scriptedBranchRequester{text: "ok"}, nil
}

func TestDispatchTeamEnforcesMonotonicSubagentNarrowing(t *testing.T) {
	profiles := map[string]model.ModelProfile{
		"lead": {Provider: "p", Model: "lead-m"},
		"sub":  {Provider: "p", Model: "sub-m"},
	}

	t.Run("narrow permission mode and allowed tools", func(t *testing.T) {
		readA := &namedRecordingTool{name: "read_a"}
		writeB := &namedRecordingTool{name: "write_b"}
		registry, err := tool.NewRegistry(
			toolRegistration(readA, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
			toolRegistration(writeB, model.ToolCategory{}, model.ToolPermissionWorkspaceWrite, false),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
			t.Fatal(err)
		}

		subReq := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"w-call","name":"write_b","arguments":"{}"}]}`),
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"worker finished"}]}]}`),
		}}
		team := &permissionTestTeamExecutor{
			profiles:   profiles,
			requesters: map[string]Requester{"lead/w1": subReq},
			prepareFn: func(state State, _ TeamAssignment) (State, error) {
				state.PermissionOverride = string(tool.PermissionModeReadOnly)
				state.AllowedTools = []string{"read_a"}
				return state, nil
			},
		}
		leadReq := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"t1","name":"delegate_team","arguments":"{\"tasks\":[{\"id\":\"w1\",\"model\":\"sub\",\"task\":\"read only\"}]}"}]}`),
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
		}}
		agent, err := NewWithOptions(leadReq, registry, AgentOptions{
			ID:        "lead",
			Profile:   "lead",
			Provider:  "p",
			Model:     "lead-m",
			Team:      team,
			Execution: ExecutionOptions{MaxTeamChildrenPerAgent: 2},
		})
		if err != nil {
			t.Fatal(err)
		}
		input, _ := model.NewResponseInput("delegate narrowed task")
		store, _ := memory.New[State](graph.JSONClone[State])
		_, result, err := agent.Start(context.Background(), "narrow-child", nil, input, TaskOptions{
			PermissionOverride: string(tool.PermissionModeFullAccess),
		}, store, graph.Options{})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if result.Status != graph.StatusCompleted {
			t.Fatalf("status = %v, want completed", result.Status)
		}
		if writeB.calls != 0 {
			t.Fatalf("write_b ran %d times, want 0", writeB.calls)
		}
		subTools := toolNames(subReq.requests[0].Tools)
		if !contains(subTools, "read_a") || contains(subTools, "write_b") {
			t.Fatalf("worker advertised tools = %v, want read_a only (not write_b)", subTools)
		}
		encodedSecond := teamResponseHistoryText(subReq.requests[1].Input)
		if !strings.Contains(encodedSecond, "write_b") || !strings.Contains(encodedSecond, "disabled") {
			t.Fatalf("expected disabled tool feedback for write_b, got %s", encodedSecond)
		}
	})

	t.Run("reject permission mode escalation", func(t *testing.T) {
		registry, _ := tool.NewRegistry()
		_ = registry.SetPermissionMode(tool.PermissionModeReadOnly)
		team := &permissionTestTeamExecutor{
			profiles: profiles,
			prepareFn: func(state State, _ TeamAssignment) (State, error) {
				state.PermissionOverride = string(tool.PermissionModeWorkspace)
				return state, nil
			},
		}
		leadReq := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"t1","name":"delegate_team","arguments":"{\"tasks\":[{\"id\":\"w1\",\"model\":\"sub\",\"task\":\"escalate\"}]}"}]}`),
		}}
		agent, _ := NewWithOptions(leadReq, registry, AgentOptions{
			ID: "lead", Profile: "lead", Provider: "p", Model: "lead-m", Team: team,
			Execution: ExecutionOptions{MaxTeamChildrenPerAgent: 2},
		})
		input, _ := model.NewResponseInput("try escalate")
		store, _ := memory.New[State](graph.JSONClone[State])
		_, result, err := agent.Start(context.Background(), "reject-escalate", nil, input, TaskOptions{
			PermissionOverride: string(tool.PermissionModeReadOnly),
		}, store, graph.Options{})
		if err == nil && result.Status != graph.StatusFailed {
			t.Fatalf("expected permission escalation failure, got status=%v err=%v", result.Status, err)
		}
	})

	t.Run("reject disabling plan mode and allow tightening into plan mode", func(t *testing.T) {
		writeB := &namedRecordingTool{name: "write_b"}
		readA := &namedRecordingTool{name: "read_a"}
		registry, _ := tool.NewRegistry(
			toolRegistration(readA, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
			toolRegistration(writeB, model.ToolCategory{}, model.ToolPermissionWorkspaceWrite, false),
		)
		_ = registry.SetPermissionMode(tool.PermissionModeWorkspace)

		teamWeaken := &permissionTestTeamExecutor{
			profiles: profiles,
			prepareFn: func(state State, _ TeamAssignment) (State, error) {
				state.PlanMode = false
				return state, nil
			},
		}
		leadReq1 := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"t1","name":"delegate_team","arguments":"{\"tasks\":[{\"id\":\"w1\",\"model\":\"sub\",\"task\":\"drop plan\"}]}"}]}`),
		}}
		agent1, _ := NewWithOptions(leadReq1, registry, AgentOptions{
			ID: "lead", Profile: "lead", Provider: "p", Model: "lead-m", Team: teamWeaken,
			Execution: ExecutionOptions{MaxTeamChildrenPerAgent: 2},
		})
		input, _ := model.NewResponseInput("drop plan")
		store1, _ := memory.New[State](graph.JSONClone[State])
		_, res1, err1 := agent1.Start(context.Background(), "weaken-plan", nil, input, TaskOptions{PlanMode: true}, store1, graph.Options{})
		if err1 == nil && res1.Status != graph.StatusFailed {
			t.Fatalf("expected error disabling parent PlanMode, got status=%v err=%v", res1.Status, err1)
		}

		subReq := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"planned ok"}]}]}`),
		}}
		teamTighten := &permissionTestTeamExecutor{
			profiles:   profiles,
			requesters: map[string]Requester{"lead/w1": subReq},
			prepareFn: func(state State, _ TeamAssignment) (State, error) {
				state.PlanMode = true
				return state, nil
			},
		}
		leadReq2 := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"t1","name":"delegate_team","arguments":"{\"tasks\":[{\"id\":\"w1\",\"model\":\"sub\",\"task\":\"enter plan\"}]}"}]}`),
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
		}}
		agent2, _ := NewWithOptions(leadReq2, registry, AgentOptions{
			ID: "lead", Profile: "lead", Provider: "p", Model: "lead-m", Team: teamTighten,
			Execution: ExecutionOptions{MaxTeamChildrenPerAgent: 2},
		})
		store2, _ := memory.New[State](graph.JSONClone[State])
		_, res2, err2 := agent2.Start(context.Background(), "tighten-plan", nil, input, TaskOptions{PlanMode: false}, store2, graph.Options{})
		if err2 != nil || res2.Status != graph.StatusCompleted {
			t.Fatalf("expected child tightened into PlanMode to succeed: status=%v err=%v", res2.Status, err2)
		}
		subTools := toolNames(subReq.requests[0].Tools)
		if !contains(subTools, "read_a") || !contains(subTools, "write_b") {
			t.Fatalf("PlanMode worker tools should follow permission mode, got %v", subTools)
		}
		if !strings.Contains(requestContextText(subReq.requests[0]), "Mode: Plan") {
			t.Fatalf("expected PlanMode worker to receive Mode: Plan instructions, got %q", requestContextText(subReq.requests[0]))
		}
	})

	t.Run("nested allowed tools intersection and disjoint rejection", func(t *testing.T) {
		agent := &Agent{}
		parent := State{AllowedTools: []string{"a", "b"}}
		child := State{AllowedTools: []string{" b ", "c", "b"}}
		narrowed, err := agent.enforceNarrowedBranchPermissions(parent, child, "nested")
		if err != nil {
			t.Fatalf("enforceNarrowedBranchPermissions: %v", err)
		}
		if len(narrowed.AllowedTools) != 1 || narrowed.AllowedTools[0] != "b" {
			t.Fatalf("intersected AllowedTools = %v, want [b]", narrowed.AllowedTools)
		}

		disjoint := State{AllowedTools: []string{"c"}}
		if _, err := agent.enforceNarrowedBranchPermissions(parent, disjoint, "disjoint"); err == nil {
			t.Fatal("expected error for non-overlapping AllowedTools")
		}
	})
}
