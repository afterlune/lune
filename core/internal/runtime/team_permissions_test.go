package runtime

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type agentScopedVisibilityPolicy struct {
	mu              sync.Mutex
	hiddenForAgent  map[string]map[string]bool
	seenAgentByTool map[string][]string
}

func (p *agentScopedVisibilityPolicy) Authorize(_ context.Context, eval publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	return publictool.PermissionVerdict{Decision: eval.DefaultDecision}, nil
}

func (p *agentScopedVisibilityPolicy) ToolVisible(ctx context.Context, name string, _ publictool.Metadata, _ string, defaultVisible bool) bool {
	agentID := publictool.CallIdentityFromContext(ctx).AgentID
	p.mu.Lock()
	if p.seenAgentByTool == nil {
		p.seenAgentByTool = make(map[string][]string)
	}
	if !slices.Contains(p.seenAgentByTool[name], agentID) {
		p.seenAgentByTool[name] = append(p.seenAgentByTool[name], agentID)
	}
	hidden := p.hiddenForAgent[agentID][name]
	p.mu.Unlock()
	if hidden {
		return false
	}
	return defaultVisible
}

type narrowingSubagentScheduler struct{}

func (narrowingSubagentScheduler) MaxParallelAgents(defaultLimit int) int { return defaultLimit }

func (narrowingSubagentScheduler) Schedule(_ context.Context, assignment SubagentAssignment) (SubagentBranchPlan, error) {
	if assignment.ID == "worker-1" {
		planMode := true
		return SubagentBranchPlan{
			PermissionMode: string(PermissionReadOnly),
			PlanMode:       &planMode,
			AllowedTools:   []string{"host_read", "host_secret"},
		}, nil
	}
	return SubagentBranchPlan{}, nil
}

type scopedTeamProvider struct {
	mu           sync.Mutex
	toolsByAgent map[string][]string
}

func (p *scopedTeamProvider) Name() string { return "host" }

func (p *scopedTeamProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	resp, err := p.CreateResponse(ctx, req, profile)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
	}
	return resp, nil
}

func (p *scopedTeamProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	key := "lead"
	if profile.Model == "worker-model" {
		key = "lead/worker-1"
	}
	names := make([]string, 0, len(req.Tools))
	for _, def := range req.Tools {
		if fn, ok := def.(publicmodel.FunctionTool); ok {
			names = append(names, fn.Name)
		}
	}
	p.mu.Lock()
	if p.toolsByAgent == nil {
		p.toolsByAgent = make(map[string][]string)
	}
	firstForAgent := false
	if _, exists := p.toolsByAgent[key]; !exists {
		p.toolsByAgent[key] = names
		firstForAgent = true
	}
	p.mu.Unlock()

	if key == "lead" && firstForAgent {
		return &publicmodel.ModelResponse{Status: "completed", Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputFunctionCall{
				CallID:    "delegate-1",
				Name:      "delegate_team",
				Arguments: `{"tasks":[{"id":"worker-1","model":"worker","task":"inspect with minimal privilege"}]}`,
			},
		}}, nil
	}
	return hostTextResponse("ok from " + key), nil
}

func TestSubagentSchedulerNarrowingAndContextAwareToolVisibilityPolicy(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	hostRead := &countedHostTool{name: "host_read", permissionClass: publictool.PermissionWorkspaceRead}
	hostSecret := &countedHostTool{name: "host_secret", permissionClass: publictool.PermissionWorkspaceRead}
	hostWrite := &countedHostTool{name: "host_write", permissionClass: publictool.PermissionWorkspaceWrite}

	readReg := hostRead.registration()
	readReg.Metadata.ReadOnly = true
	secretReg := hostSecret.registration()
	secretReg.Metadata.ReadOnly = true
	writeReg := hostWrite.registration()
	writeReg.Metadata.ReadOnly = false

	provider := &scopedTeamProvider{}
	policy := &agentScopedVisibilityPolicy{
		hiddenForAgent: map[string]map[string]bool{
			"lead/worker-1": {"host_secret": true},
		},
	}

	cfg := testProtocolConfig(runtimeTestConfig(workspace, stateDir, provider))
	cfg.ModelConfig.Profiles["worker"] = publicmodel.ModelProfile{
		Provider: "host",
		Model:    "worker-model",
	}
	cfg.Execution.MaxTeamChildrenPerAgent = 2
	cfg.Execution.MaxTeamDepth = 2
	cfg.Tools = []publictool.Registration{readReg, secretReg, writeReg}
	cfg.PermissionPolicy = policy
	cfg.SubagentScheduler = narrowingSubagentScheduler{}

	coreClient, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = coreClient.Close(context.Background()) })

	saved, err := coreClient.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := coreClient.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "run narrowed worker"),
		PermissionMode: PermissionFullAccess,
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.WaitTurn(context.Background(), sub.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != TaskCompleted {
		t.Fatalf("status = %v, want completed", res.Status)
	}

	provider.mu.Lock()
	leadTools := provider.toolsByAgent["lead"]
	workerTools := provider.toolsByAgent["lead/worker-1"]
	provider.mu.Unlock()

	for _, wantLead := range []string{"host_read", "host_secret", "host_write"} {
		if !slices.Contains(leadTools, wantLead) {
			t.Fatalf("lead tools = %v, missing %q", leadTools, wantLead)
		}
	}
	if !slices.Contains(workerTools, "host_read") {
		t.Fatalf("worker-1 tools = %v, missing host_read", workerTools)
	}
	if slices.Contains(workerTools, "host_secret") {
		t.Fatalf("worker-1 tools = %v, expected context-aware policy to hide host_secret", workerTools)
	}
	if slices.Contains(workerTools, "host_write") {
		t.Fatalf("worker-1 tools = %v, expected read-only/PlanMode narrowing to hide host_write", workerTools)
	}
	policy.mu.Lock()
	seenAgents := slices.Clone(policy.seenAgentByTool["host_secret"])
	policy.mu.Unlock()
	if !slices.Contains(seenAgents, "lead") || !slices.Contains(seenAgents, "lead/worker-1") {
		t.Fatalf("policy seenAgentByTool[host_secret] = %v, want both lead and lead/worker-1", seenAgents)
	}
	if _, err := rt.PendingRequests(context.Background()); err != nil {
		t.Fatalf("PendingRequests: %v", err)
	}
	_ = json.RawMessage(nil)
}
