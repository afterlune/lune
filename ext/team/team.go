// Package team implements parallel multi-agent delegation as an external
// extension with its own luneGraph fan-out/join runner persisted into
// storage.GraphStore under runID = "team:" + executionID + ":" + callID.
package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	graphmemory "github.com/afterlune/luneGraph/checkpoint/memory"
)

type teamDepthContextKey struct{}

func teamDepthFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	depth, _ := ctx.Value(teamDepthContextKey{}).(int)
	return depth
}

func withTeamDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, teamDepthContextKey{}, depth)
}

const (
	// ToolName is the declared model-visible tool name.
	ToolName = "delegate_team"
	// WaitKindDispatch identifies async external subagent dispatch suspensions.
	WaitKindDispatch = "subagent_dispatch"

	DispatchTask = "task"
	DispatchFork = "fork"
)

// Assignment describes one parallel team member task.
type Assignment struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	Task  string `json:"task"`
}

// MemberResult is the output produced by one team member branch.
type MemberResult struct {
	ID          string `json:"id"`
	Model       string `json:"model"`
	Provider    string `json:"provider,omitempty"`
	ContextMode string `json:"context_mode,omitempty"`
	Text        string `json:"text,omitempty"`
	Error       string `json:"error,omitempty"`
}

// DispatchRequest is the metadata attached to SuspendError when async external
// dispatch is enabled.
type DispatchRequest struct {
	DispatchID       string       `json:"dispatch_id"`
	ExecutionID      string       `json:"execution_id"`
	CallID           string       `json:"call_id"`
	Mode             string       `json:"mode"`
	MinimumSuccesses int          `json:"minimum_successes"`
	Tasks            []Assignment `json:"tasks"`
}

// MemberRunner executes a single team member assignment inside a fan-out branch.
type MemberRunner func(ctx context.Context, mode string, assignment Assignment) (MemberResult, error)

// Options configures the external team Runner.
type Options struct {
	Profiles          []string
	MaxChildren       int
	MaxDepth          int
	MaxParallel       int
	AsyncDispatch     bool
	Store             graph.Store[graphState]
	RunMember         MemberRunner
	DefaultMinSuccess int
}

type graphState struct {
	Mode       string         `json:"mode"`
	Assignment Assignment     `json:"assignment,omitzero"`
	Result     MemberResult   `json:"result,omitzero"`
	Results    []MemberResult `json:"results,omitempty"`
	Tasks      []Assignment   `json:"tasks,omitempty"`
}

// Runner owns an independent luneGraph fan-out/join workflow for delegate_team.
type Runner struct {
	mu       sync.RWMutex
	opts     Options
	compiled *graph.Runner[graphState]
}

// NewRunner compiles the standalone team fan-out/join luneGraph workflow.
func NewRunner(opts Options) (*Runner, error) {
	if opts.Store == nil && !opts.AsyncDispatch {
		memStore, err := graphmemory.New[graphState](graph.JSONClone[graphState])
		if err != nil {
			return nil, fmt.Errorf("create team graph store: %w", err)
		}
		opts.Store = memStore
	}
	opts.Profiles = append([]string(nil), opts.Profiles...)
	r := &Runner{opts: opts}
	wf := graph.New[graphState]("dispatch")
	if err := wf.AddNode(graph.NodeSpec[graphState]{
		Name:    "dispatch",
		OnError: graph.FailExecution,
		Run: func(_ context.Context, _ graph.CallInfo, state graphState) (graph.Transition[graphState], error) {
			if len(state.Tasks) == 0 {
				return graph.EndExecution(state), nil
			}
			branches := make([]graph.Branch[graphState], len(state.Tasks))
			for i, a := range state.Tasks {
				branches[i] = graph.Branch[graphState]{
					Target: "worker",
					State:  graphState{Mode: state.Mode, Assignment: a},
				}
			}
			return graph.FanOut(state, branches...), nil
		},
	}); err != nil {
		return nil, err
	}
	if err := wf.AddNode(graph.NodeSpec[graphState]{
		Name:    "worker",
		OnError: graph.FailInvocation,
		Run: func(ctx context.Context, _ graph.CallInfo, state graphState) (graph.Transition[graphState], error) {
			r.mu.RLock()
			runMember := r.opts.RunMember
			r.mu.RUnlock()
			if runMember == nil {
				state.Result = MemberResult{
					ID:          state.Assignment.ID,
					Model:       state.Assignment.Model,
					ContextMode: state.Mode,
					Error:       "no team member runner configured",
				}
				return graph.CompleteBranch(state), nil
			}
			res, err := runMember(withTeamDepth(ctx, teamDepthFromContext(ctx)+1), state.Mode, state.Assignment)
			if err != nil {
				res = MemberResult{
					ID:          state.Assignment.ID,
					Model:       state.Assignment.Model,
					ContextMode: state.Mode,
					Error:       err.Error(),
				}
			} else {
				if res.ID == "" {
					res.ID = state.Assignment.ID
				}
				if res.Model == "" {
					res.Model = state.Assignment.Model
				}
				if res.ContextMode == "" {
					res.ContextMode = state.Mode
				}
			}
			state.Result = res
			return graph.CompleteBranch(state), nil
		},
	}); err != nil {
		return nil, err
	}
	if err := wf.AddJoin(graph.JoinSpec[graphState]{
		Name:         "join",
		FanOutSource: "dispatch",
		OnError:      graph.FailExecution,
		Merge: func(_ context.Context, _ graph.CallInfo, parent graphState, branches []graph.BranchResult[graphState]) (graphState, error) {
			results := make([]MemberResult, len(branches))
			for i, b := range branches {
				if b.OK() {
					results[i] = b.State.Result
				} else {
					a := Assignment{}
					if i < len(parent.Tasks) {
						a = parent.Tasks[i]
					}
					results[i] = MemberResult{
						ID:          a.ID,
						Model:       a.Model,
						ContextMode: parent.Mode,
						Error:       b.Error,
					}
				}
			}
			parent.Results = results
			return parent, nil
		},
	}); err != nil {
		return nil, err
	}
	if err := wf.AddNode(graph.NodeSpec[graphState]{
		Name:    "done",
		OnError: graph.FailExecution,
		Run: func(_ context.Context, _ graph.CallInfo, state graphState) (graph.Transition[graphState], error) {
			return graph.EndExecution(state), nil
		},
	}); err != nil {
		return nil, err
	}
	if err := wf.AddEdge("dispatch", "worker"); err != nil {
		return nil, err
	}
	if err := wf.AddEdge("join", "done"); err != nil {
		return nil, err
	}
	compiled, err := wf.Compile(graph.Config[graphState]{
		DefinitionID: "lune.team.v1",
		Clone:        graph.JSONClone[graphState],
	})
	if err != nil {
		return nil, err
	}
	r.compiled = compiled
	return r, nil
}

// RunID returns the deterministic graph run ID for an invocation.
func RunID(executionID, callID string) string {
	return "team:" + executionID + ":" + callID
}

// Config returns the active team limits for this runner.
func (r *Runner) Config() Config {
	if r == nil {
		return Config{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return Config{
		MaxChildrenPerAgent: r.opts.MaxChildren,
		MaxDepth:            r.opts.MaxDepth,
	}
}

// UpdateConfig atomically updates team limits, parallelism, and selectable profiles.
func (r *Runner) UpdateConfig(cfg Config, maxParallel int, profiles []string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.opts.MaxChildren = cfg.MaxChildrenPerAgent
	r.opts.MaxDepth = cfg.MaxDepth
	if maxParallel >= 0 {
		r.opts.MaxParallel = maxParallel
	}
	if profiles != nil {
		r.opts.Profiles = append([]string(nil), profiles...)
	}
	r.mu.Unlock()
}

// ToolDefinition returns the byte-stable delegate_team tool definition.
func (r *Runner) ToolDefinition() publictool.Definition {
	r.mu.RLock()
	profileIDs := append([]string(nil), r.opts.Profiles...)
	r.mu.RUnlock()
	sort.Strings(profileIDs)
	parameters, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{
				"type": "string", "enum": []string{DispatchTask, DispatchFork},
				"description": "task is isolated. fork inherits context and may reuse cache only for the same provider/model; other profiles receive only their assignment.",
			},
			"tasks": map[string]any{
				"type":     "array",
				"minItems": 1,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":    map[string]any{"type": "string", "description": "Short unique name for this team member."},
						"model": map[string]any{"type": "string", "enum": profileIDs},
						"task":  map[string]any{"type": "string", "description": "A bounded, independent task for this member."},
					},
					"required":             []string{"id", "model", "task"},
					"additionalProperties": false,
				},
			},
			"minimum_successes": map[string]any{
				"anyOf": []any{
					map[string]any{"type": "integer", "minimum": 0},
					map[string]any{"type": "null"},
				},
				"description": "Minimum successful members before results can merge. Use null to inherit the host default; zero waits for every member.",
			},
		},
		"required":             []string{"mode", "tasks", "minimum_successes"},
		"additionalProperties": false,
	})
	strict := true
	return publictool.Definition{
		Name:        ToolName,
		Description: "Delegate independent tasks in parallel with distinct deliverables. task gives each member only its assignment. fork inherits parent context and may reuse cache only for the same provider/model; other profiles receive only their assignment and should inspect the workspace. Include needed findings. Members share workspace and permissions. Synthesize results. minimum_successes null uses host default; zero waits for all.",
		Parameters:  parameters,
		Strict:      &strict,
	}
}

// ParseAssignments decodes and validates delegate_team arguments.
func (r *Runner) ParseAssignments(raw json.RawMessage) (mode string, tasks []Assignment, minSuccess int, err error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	var req struct {
		Mode             json.RawMessage `json:"mode,omitempty"`
		Tasks            []Assignment    `json:"tasks"`
		MinimumSuccesses *int            `json:"minimum_successes,omitempty"`
	}
	if err = decoder.Decode(&req); err != nil {
		return "", nil, 0, err
	}
	if err = decoder.Decode(new(any)); err != io.EOF {
		return "", nil, 0, errors.New("expected one JSON object")
	}
	mode = DispatchTask
	if len(req.Mode) > 0 {
		if err = json.Unmarshal(req.Mode, &mode); err != nil {
			return "", nil, 0, fmt.Errorf("mode must be a string: %w", err)
		}
	}
	if mode != DispatchTask && mode != DispatchFork {
		return "", nil, 0, fmt.Errorf("unsupported mode %q", mode)
	}
	if len(req.Tasks) == 0 {
		return "", nil, 0, errors.New("tasks must not be empty")
	}
	r.mu.RLock()
	maxChildren := r.opts.MaxChildren
	defaultMinSuccess := r.opts.DefaultMinSuccess
	r.mu.RUnlock()
	if maxChildren > 0 && len(req.Tasks) > maxChildren {
		return "", nil, 0, fmt.Errorf("team size %d exceeds limit %d", len(req.Tasks), maxChildren)
	}
	seen := make(map[string]bool, len(req.Tasks))
	for i := range req.Tasks {
		req.Tasks[i].ID = strings.TrimSpace(req.Tasks[i].ID)
		if req.Tasks[i].ID == "" || seen[req.Tasks[i].ID] {
			return "", nil, 0, errors.New("team tasks require unique non-empty IDs")
		}
		seen[req.Tasks[i].ID] = true
		if strings.TrimSpace(req.Tasks[i].Task) == "" {
			return "", nil, 0, errors.New("team task description must not be empty")
		}
	}
	minSuccess = defaultMinSuccess
	if req.MinimumSuccesses != nil {
		minSuccess = *req.MinimumSuccesses
	}
	return mode, req.Tasks, minSuccess, nil
}

// Registration returns the standard tool.Registration for delegate_team.
func (r *Runner) Registration() publictool.Registration {
	return publictool.Registration{
		Tool: teamTool{runner: r},
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "team", Description: "Delegate independent tasks in parallel."},
			PermissionClass: publictool.PermissionSessionControl,
			ReadOnly:        false,
			AlwaysVisible:   true,
		},
	}
}

type teamTool struct {
	runner *Runner
}

func (t teamTool) Definition() publictool.Definition { return t.runner.ToolDefinition() }

func (t teamTool) Run(ctx context.Context, args json.RawMessage) publictool.Result {
	mode, tasks, minSuccess, err := t.runner.ParseAssignments(args)
	if err != nil {
		return publictool.Result{Err: err}
	}
	t.runner.mu.RLock()
	asyncDispatch := t.runner.opts.AsyncDispatch
	store := t.runner.opts.Store
	maxParallel := t.runner.opts.MaxParallel
	maxDepth := t.runner.opts.MaxDepth
	t.runner.mu.RUnlock()
	effectiveDepth := maxDepth
	if effectiveDepth <= 0 {
		effectiveDepth = DefaultMaxDepth
	}
	if depth := teamDepthFromContext(ctx); depth >= effectiveDepth {
		return publictool.Result{Err: fmt.Errorf("team delegation depth %d exceeds limit %d", depth+1, effectiveDepth)}
	}
	identity := publictool.CallIdentityFromContext(ctx)
	callID := publictool.InvocationID(ctx)
	if callID == "" {
		callID = "team-call"
	}
	runID := RunID(identity.ExecutionID, callID)
	if asyncDispatch {
		meta, _ := json.Marshal(DispatchRequest{
			DispatchID:       runID,
			ExecutionID:      identity.ExecutionID,
			CallID:           callID,
			Mode:             mode,
			MinimumSuccesses: minSuccess,
			Tasks:            tasks,
		})
		return publictool.Result{
			Err: &publictool.SuspendError{
				WaitID:   runID,
				Kind:     WaitKindDispatch,
				Reason:   "waiting for external subagent dispatch",
				Metadata: meta,
			},
		}
	}
	if store == nil {
		return publictool.Result{Err: errors.New("team graph store is unavailable")}
	}
	_, res, err := t.runner.compiled.Start(ctx, runID, graphState{Mode: mode, Tasks: tasks}, store, graph.Options{
		MaxConcurrency: maxParallel,
	})
	if err != nil {
		return publictool.Result{Err: err}
	}
	var results []MemberResult
	if res.Final != nil {
		results = res.Final.Results
	}
	data, err := json.Marshal(struct {
		RunID   string         `json:"run_id"`
		Results []MemberResult `json:"results"`
	}{RunID: runID, Results: results})
	return publictool.Result{Output: string(data), Err: err}
}

// WaitHost abstracts Core's external wait API for async subagent dispatch.
type WaitHost interface {
	PendingExternalWaits(ctx context.Context, sessionID string) ([]core.ExternalWaitInfo, error)
	CompleteExternalWait(ctx context.Context, sessionID, waitID string, result core.ExternalWaitResult) error
}

// PendingDispatches returns all suspended async delegate_team waits for sessionID.
func PendingDispatches(ctx context.Context, host WaitHost, sessionID string) ([]DispatchRequest, error) {
	if host == nil || ctx == nil || sessionID == "" {
		return nil, errors.New("wait host, context, and session id are required")
	}
	waits, err := host.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var out []DispatchRequest
	for _, w := range waits {
		if w.Kind != WaitKindDispatch {
			continue
		}
		var req DispatchRequest
		if len(w.Metadata) > 0 && json.Unmarshal(w.Metadata, &req) == nil {
			out = append(out, req)
		}
	}
	return out, nil
}

// CompleteAsyncDispatch completes a suspended async delegate_team wait by
// delivering formatted MemberResult output via Core.CompleteExternalWait.
func CompleteAsyncDispatch(ctx context.Context, host WaitHost, sessionID, dispatchID string, results []MemberResult) error {
	if host == nil || ctx == nil || sessionID == "" || dispatchID == "" {
		return errors.New("wait host, context, session id, and dispatch id are required")
	}
	waits, err := host.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return err
	}
	matched := ""
	for _, w := range waits {
		if w.Kind == WaitKindDispatch && (w.ID == dispatchID || w.WaitID == dispatchID) {
			matched = w.ID
			break
		}
	}
	if matched == "" {
		return fmt.Errorf("subagent dispatch %q is no longer pending in this session", dispatchID)
	}
	encoded, err := json.Marshal(struct {
		DispatchID string         `json:"dispatch_id"`
		Results    []MemberResult `json:"results"`
	}{DispatchID: dispatchID, Results: results})
	if err != nil {
		return err
	}
	return host.CompleteExternalWait(ctx, sessionID, matched, core.ExternalWaitResult{
		Output: string(encoded),
	})
}

// Unused import guard for storage package reference.
var _ storage.GraphStore
