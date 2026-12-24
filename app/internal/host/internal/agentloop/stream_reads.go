package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
)

// The registry must explicitly attest to the implementation and path scope.
// Custom executors and instruction providers retain whole-batch preflight.
func (a *Agent) canStreamReads(state State) bool {
	_, ok := a.tools.(*runtimepermission.Registry)
	return ok && !a.options.CustomInstructionProvider && (state.MaxToolRounds == 0 || state.ToolRounds < state.MaxToolRounds)
}

type readStream struct {
	Requester
	stream  StreamingRequester
	agent   *Agent
	state   State
	outputs map[int]model.InputFunctionCallOutput
	toolErr error
}

// Each transport attempt owns its workers. Only validated output values cross
// the model step checkpoint, never a channel, context or running goroutine.
func (r *readStream) StreamResponse(ctx context.Context, req model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	r.outputs = nil
	r.toolErr = nil
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var calls []model.OutputFunctionCall
	var byID map[string]int
	var starts []string
	var jobs chan model.OutputFunctionCall
	var done chan struct{}
	var results []*batchCompletion
	var conflict, dispatcherErr error
	var start time.Time
	closed := false
	lastIndex := -1
	observe := func(e model.ModelStreamEvent) error {
		if e.Type == model.ModelStreamToolStarted && e.ToolCall != nil && !closed {
			starts = append(starts, e.ToolCall.CallID)
		}
		if e.Type != model.ModelStreamToolCompleted {
			if emit == nil {
				return nil
			}
			return emit(e)
		}
		if closed {
			return nil
		}
		if e.ToolCall == nil || e.OutputIndex == nil || strings.TrimSpace(e.ToolCall.CallID) == "" || r.state.SeenCallIDs[e.ToolCall.CallID] {
			closed = true
			return nil
		}
		call := *e.ToolCall
		// Avoid starting a dispatcher or validating the rest of a non-read batch.
		// Recheck the concrete implementation and authorization in the worker.
		meta, ok := r.agent.tools.ToolMetadata(call.Name)
		if !ok || !meta.ReadOnly || meta.PermissionClass != modelruntime.ToolPermissionWorkspaceRead {
			closed = true
			return nil
		}
		if i, exists := byID[call.CallID]; exists {
			if !sameCall(calls[i], call) {
				conflict = fmt.Errorf("conflicting streamed tool call %q", call.CallID)
				return conflict
			}
			return nil
		}
		if *e.OutputIndex <= lastIndex || len(starts) > len(calls) && starts[len(calls)] != call.CallID {
			closed = true
			return nil
		}
		lastIndex = *e.OutputIndex
		if jobs == nil {
			start = time.Now()
			byID = make(map[string]int)
			jobs = make(chan model.OutputFunctionCall, parallelToolLimit(r.state))
			done = make(chan struct{})
			go func() {
				defer close(done)
				defer lune.CatchPanic("stream read preflight", &dispatcherErr)
				results = r.readPrefix(ctx, jobs)
			}()
		}
		// Backpressure must never stall the provider. Leave the rest to the tool step.
		select {
		case jobs <- call:
			byID[call.CallID] = len(calls)
			calls = append(calls, call)
		default:
			closed = true
		}
		return nil
	}
	// A provider panic must not strand a dispatcher waiting for the next item.
	defer func() {
		if jobs != nil {
			cancel()
			close(jobs)
			<-done
		}
	}()
	response, err := r.stream.StreamResponse(ctx, req, observe)
	if jobs == nil {
		return response, err
	}
	overlap := time.Since(start)
	if err == nil && conflict != nil {
		err = conflict
	}
	if err == nil && response != nil && response.Status != "failed" {
		final := responseFunctionCalls(response.Output)
		for i, c := range calls {
			if i >= len(final) || !sameCall(c, final[i]) {
				err = fmt.Errorf("streamed tool call %q differs from final response", c.CallID)
				break
			}
		}
	}
	if err != nil || response == nil || response.Status == "failed" {
		cancel()
	}
	close(jobs)
	<-done
	jobs = nil
	if dispatcherErr != nil {
		return nil, dispatcherErr
	}
	if err != nil || response == nil || response.Status == "failed" {
		return response, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for _, result := range results {
		if errors.Is(result.err, runtimepermission.ErrDeferStreamRead) {
			continue
		}
		if result.err != nil {
			r.toolErr = result.err
			return response, nil
		}
		if r.outputs == nil {
			r.outputs = make(map[int]model.InputFunctionCallOutput)
		}
		r.outputs[result.idx] = result.output
	}
	if len(results) > 0 {
		r.agent.options.Logger.DebugContext(ctx, "streamed workspace reads", "started", len(results), "reusable", len(r.outputs), "overlap_window", overlap)
	}
	return response, nil
}

func sameCall(a, b model.OutputFunctionCall) bool {
	return a.CallID == b.CallID && a.Name == b.Name && a.Arguments == b.Arguments
}

func (r *readStream) readPrefix(ctx context.Context, jobs <-chan model.OutputFunctionCall) []*batchCompletion {
	a, state := r.agent, r.state
	ctx = runtimepermission.StreamReadContext(ctx)
	slots := make(chan struct{}, parallelToolLimit(state))
	var wg sync.WaitGroup
	defer wg.Wait()
	var results []*batchCompletion
	for call := range jobs {
		if ctx.Err() != nil || !strings.HasPrefix(strings.TrimSpace(call.Arguments), "{") || !json.Valid([]byte(call.Arguments)) {
			break
		}
		idx := len(results)
		id := toolInvocationID(state, idx, call)
		toolCtx := a.buildBusinessToolContext(ctx, state, id)
		if !a.canBatchParallelCall(ctx, state, a.permissionMode(state), call, id) {
			break
		}
		if load := a.options.ProjectInstructionsForTool; load != nil {
			additions, err := load(toolCtx, state, call)
			var changed bool
			state.ProjectInstructions, changed = mergeProjectInstructions(state.ProjectInstructions, additions)
			if err != nil || changed {
				break
			}
		}
		select {
		case <-ctx.Done():
			return results
		case slots <- struct{}{}:
		}
		if ctx.Err() != nil {
			break
		}
		snapshot := state
		result := &batchCompletion{idx: idx}
		results = append(results, result)
		wg.Go(func() {
			defer func() { <-slots }()
			readCtx := ctx
			if timeout := snapshot.Execution.ToolTimeout; timeout > 0 {
				var cancel context.CancelFunc
				readCtx, cancel = context.WithTimeout(readCtx, timeout)
				defer cancel()
			}
			result.output, result.err = a.executeBusinessTool(readCtx, snapshot, call, id)
		})
	}
	return results
}

type batchCompletion struct {
	idx    int
	output model.InputFunctionCallOutput
	err    error
}
