package agentloop

import (
	"context"
	"errors"
	"reflect"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Only the lead loop path owns the slot. The worker publishes once via done.
// Nothing in the slot is checkpointed or shared between loop executions.
type compactionScopeKey struct{}
type compactionScope struct {
	parent  context.Context
	pending *backgroundCompaction
	failed  bool
}

type backgroundCompaction struct {
	cancel                                  context.CancelFunc
	done                                    chan struct{}
	input                                   model.ResponseInput
	model, provider, protocol, instructions string
	tools, binding, reasoning               string
	threshold, usable                       int64
	result                                  CompactionResult
	err                                     error
}

// WithCompactionScope binds the worker to a loop drive, including returns
// for approvals or recovery. Individual step contexts expire too early.
func WithCompactionScope(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		return nil, func() {}
	}
	scope := &compactionScope{parent: ctx}
	return context.WithValue(ctx, compactionScopeKey{}, scope), scope.stop
}

func (s *compactionScope) stop() {
	if job := s.pending; job != nil {
		job.cancel()
		<-job.done
		s.pending = nil
	}
}

func (a *Agent) startBackgroundCompaction(ctx context.Context, state State, req model.ModelRequest, threshold int64, server bool) {
	if !state.AutoCompact || server || state.Compaction.Available() || a.options.Compactor != nil ||
		threshold <= 0 || req.Input == nil || state.Execution.TokenBudget > 0 || ctx.Err() != nil {
		return
	}
	scope, _ := ctx.Value(compactionScopeKey{}).(*compactionScope)
	if scope == nil || scope.pending != nil || scope.failed {
		return
	}
	// Begin within the last tenth of the existing local compaction trigger.
	before := state.LastRequest.InputTokens
	if before == 0 {
		before = modelruntime.EstimateInputTokens(req)
	}
	if before < threshold-threshold/10 {
		return
	}
	input, err := modelruntime.CloneResponseInput(*req.Input)
	if err != nil {
		return
	}
	req.Input = &input
	var worker context.Context
	var cancel context.CancelFunc
	if timeout := state.Execution.ModelTimeout; timeout > 0 {
		worker, cancel = context.WithTimeout(scope.parent, timeout)
	} else {
		worker, cancel = context.WithCancel(scope.parent)
	}
	job := &backgroundCompaction{
		cancel: cancel, done: make(chan struct{}), input: input,
		binding: state.ModelBinding, reasoning: requestFingerprint(req.Reasoning), model: req.Model, provider: state.Provider, protocol: state.Protocol, instructions: req.Instructions, tools: requestFingerprint(req.Tools),
		threshold: threshold, usable: state.ContextWindow - state.ReserveOutputTokens,
	}
	scope.pending = job
	opts := CompactionOptions{
		ContextWindow: state.ContextWindow, ReserveOutputTokens: state.ReserveOutputTokens,
		Ratio: state.AutoCompactThreshold, MeasuredInputTokens: before, Reason: "background", Force: true,
	}
	// Keep usage tracking and token reservation. Leave retries to the foreground.
	state.Execution.ModelMaxAttempts = 1
	go func() {
		defer close(job.done)
		defer cancel()
		// A worker panic must not bring down the process.
		defer func() {
			if recover() != nil {
				job.err = errors.New("background compaction panicked")
			}
		}()
		job.result, job.err = CompactHistory(worker, req, opts, func(ctx context.Context, summary model.ModelRequest) (string, error) {
			return a.sendSummaryRequest(ctx, state, summary)
		})
	}()
}

func (a *Agent) takeBackgroundCompaction(ctx context.Context, state State, req model.ModelRequest, before, threshold int64, force bool) (CompactionResult, bool) {
	var none CompactionResult
	scope, _ := ctx.Value(compactionScopeKey{}).(*compactionScope)
	if scope == nil || scope.pending == nil {
		return none, false
	}
	job := scope.pending
	n := len(job.input.Items)
	if force || req.Input == nil || job.threshold != threshold || job.usable != state.ContextWindow-state.ReserveOutputTokens ||
		job.binding != state.ModelBinding || requestFingerprint(req.Reasoning) != job.reasoning || req.Model != job.model || state.Provider != job.provider || state.Protocol != job.protocol || req.Instructions != job.instructions || requestFingerprint(req.Tools) != job.tools ||
		len(req.Input.Items) < n || !reflect.DeepEqual(req.Input.Items[:n], job.input.Items) {
		scope.stop()
		return none, false
	}
	select {
	case <-job.done:
	default:
		if before < threshold {
			return none, false
		}
		// Once due, join rather than bill a duplicate summary for the same prefix.
		select {
		case <-job.done:
		case <-ctx.Done():
			scope.stop()
			return none, false
		}
	}
	scope.stop()
	result := job.result
	if job.err != nil || !result.Compacted || ctx.Err() != nil {
		scope.failed = true
		if a.options.Logger != nil {
			a.options.Logger.DebugContext(ctx, "background summary unavailable", "threshold", threshold, "foreground_due", before >= threshold)
		}
		return none, false
	}
	// The snapshot ends before the new tool calls. Preserve the full exchange
	// together with all subsequent steering messages and runtime updates.
	result.Items = append(result.Items, req.Input.Items[n:]...)
	result.Before = before
	result.After = modelruntime.EstimateInputTokens(withInput(req, result.Items))
	if result.After >= before || result.After >= threshold || result.After > job.usable {
		scope.failed = true
		return none, false
	}
	return result, true
}
