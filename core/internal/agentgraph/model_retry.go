package agentgraph

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"math/rand/v2"
	"regexp"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
)

type retryTiming struct {
	now    func() time.Time
	wait   func(context.Context, time.Duration) error
	jitter func() time.Duration
}

func defaultRetryTiming() *retryTiming {
	return &retryTiming{now: time.Now, jitter: func() time.Duration { return time.Duration(rand.Int64N(int64(250*time.Millisecond) + 1)) }, wait: func(ctx context.Context, delay time.Duration) error {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}}
}

type attemptFailure struct {
	failure publicmodel.Failure
	cause   error
}

var failureParameterPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:(?:\.[A-Za-z_][A-Za-z0-9_]*)|(?:\[[0-9]+\]))*$`)

func (e *attemptFailure) Error() string { return e.cause.Error() }
func (e *attemptFailure) Unwrap() error { return e.cause }

// Every attempt passes through the usage-tracking requester. The request and
// backoff share one deadline; an unsuccessful response never enters history.
func (a *Agent) sendModel(ctx context.Context, state State, requester Requester, request model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	timing := a.options.retry
	if timing == nil {
		timing = defaultRetryTiming()
	}
	maxAttempts := state.Execution.ModelMaxAttempts
	if maxAttempts == 0 {
		maxAttempts = 3
	}
	trace := model.RequestTraceFromContext(ctx)
	if trace.ID == "" {
		trace = traceRequest(state, request, state.ExecutionID+":aux:"+cryptorand.Text(), a.permissionMode(state))
	}
	streamStarted := false
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		trace.Attempt = attempt
		attemptCtx := model.WithRequestTrace(ctx, trace)
		attemptCtx, cacheWire := a.options.CacheWire.WithAttempt(attemptCtx, a.options.Logger, trace.ID, trace.Attempt, string(model.UsagePurposeFromContext(ctx)), threadCacheID(state))
		cacheWire.SetIdentity(state.Provider, request.Model)
		a.options.Logger.InfoContext(ctx, "model request attempt", "session_run_id", state.RunID, "execution_id", state.ExecutionID, "agent_id", state.AgentID, "request_id", trace.ID, "attempt", attempt, "instructions_hash", trace.Instructions, "tools_hash", trace.Tools, "history_hash", trace.History, "local_changes", trace.Changes)
		var response *model.ModelResponse
		var err error
		if streaming, ok := requester.(StreamingRequester); ok && emit != nil {
			response, err = streaming.StreamResponse(attemptCtx, request, func(event model.ModelStreamEvent) error { streamStarted = true; return emit(event) })
		} else {
			response, err = requester.CreateResponse(attemptCtx, request)
		}
		cacheWire.LogUsage(attemptCtx, response)
		if err == nil && response != nil && response.Status == "failed" {
			if response.Error != nil {
				err = model.ResponseFailure(response.Error)
			} else {
				err = &publicmodel.RequestError{Category: publicmodel.ErrorUnknown}
			}
		}
		if err == nil {
			return response, nil
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		deadline, hasDeadline := ctx.Deadline()
		requestErr, decision := defaultRetryDecision(err, attempt, maxAttempts, streamStarted, timing, deadline, hasDeadline)
		if a.options.RetryPolicy != nil {
			var policyReqErr *publicmodel.RequestError
			if requestErr != nil {
				copied := *requestErr
				policyReqErr = &copied
			}
			identity := publictool.CallIdentityFromContext(ctx)
			custom := a.options.RetryPolicy.EvaluateRetry(ctx, ModelRetryInput{
				SessionID:       identity.SessionID,
				ExecutionID:     state.ExecutionID,
				AgentID:         state.AgentID,
				TeamBranch:      state.TeamBranch,
				Model:           request.Model,
				Provider:        state.Provider,
				Attempt:         attempt,
				MaxAttempts:     maxAttempts,
				StreamStarted:   streamStarted,
				Deadline:        deadline,
				HasDeadline:     hasDeadline,
				Err:             err,
				RequestErr:      policyReqErr,
				DefaultDecision: decision,
			})
			if custom.Action == "" {
				custom.Action = decision.Action
			}
			if custom.Delay < 0 {
				custom.Delay = 0
			}
			decision = custom
			if policyReqErr != nil {
				requestErr = policyReqErr
			}
		}
		if decision.Action == ModelRetryFail {
			return nil, err
		}
		var effectiveReqErr publicmodel.RequestError
		if requestErr != nil {
			effectiveReqErr = *requestErr
		} else {
			effectiveReqErr = publicmodel.RequestError{Category: publicmodel.ErrorUnknown, Cause: err}
		}
		if decision.Category != "" {
			effectiveReqErr.Category = decision.Category
		}
		if effectiveReqErr.Category == "" {
			effectiveReqErr.Category = publicmodel.ErrorUnknown
		}
		effectiveReqErr.Code = failureIdentifier(effectiveReqErr.Code)
		effectiveReqErr.RequestID = failureIdentifier(effectiveReqErr.RequestID)
		if decision.Action == ModelRetryWait && hasDeadline && !timing.now().Add(decision.Delay).Before(deadline) {
			decision.Action = ModelRetryPause
		}
		failure := publicmodel.Failure{
			Category:       effectiveReqErr.Category,
			StatusCode:     effectiveReqErr.StatusCode,
			Code:           effectiveReqErr.Code,
			Parameter:      safeFailureParameter(effectiveReqErr.Parameter),
			RequestID:      effectiveReqErr.RequestID,
			Attempts:       attempt,
			StreamStarted:  streamStarted,
			RetryNotBefore: timing.now().Add(decision.Delay),
		}
		if decision.Action == ModelRetryPause {
			return nil, &attemptFailure{failure: failure, cause: &effectiveReqErr}
		}
		if a.options.ModelObserver != nil {
			a.options.ModelObserver(state, "retry", failure)
		}
		a.options.Logger.InfoContext(ctx, "model request retry", "category", failure.Category, "status", failure.StatusCode, "attempt", attempt)
		if decision.Delay > 0 {
			if err := timing.wait(ctx, decision.Delay); err != nil {
				if errors.Is(err, context.Canceled) {
					return nil, err
				}
				return nil, &attemptFailure{failure: failure, cause: &effectiveReqErr}
			}
		} else if err := ctx.Err(); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			return nil, &attemptFailure{failure: failure, cause: &effectiveReqErr}
		}
	}
}

func safeFailureParameter(value string) string {
	if len(value) > 256 || !failureParameterPattern.MatchString(value) {
		return ""
	}
	return value
}

func defaultRetryDecision(err error, attempt, maxAttempts int, streamStarted bool, timing *retryTiming, deadline time.Time, hasDeadline bool) (*publicmodel.RequestError, ModelRetryDecision) {
	var requestErr *publicmodel.RequestError
	if !errors.As(err, &requestErr) {
		if errors.Is(err, context.DeadlineExceeded) {
			requestErr = &publicmodel.RequestError{Category: publicmodel.ErrorTimeout, Cause: err}
		} else if streamStarted {
			requestErr = &publicmodel.RequestError{Category: publicmodel.ErrorProtocol, Cause: err}
		} else {
			return nil, ModelRetryDecision{Action: ModelRetryFail}
		}
	}
	copied := *requestErr
	copied.Code = failureIdentifier(copied.Code)
	copied.RequestID = failureIdentifier(copied.RequestID)
	if !copied.Retryable() && !streamStarted {
		return &copied, ModelRetryDecision{Action: ModelRetryFail, Category: copied.Category}
	}
	delay := time.Second
	for n := 1; n < attempt && delay < 8*time.Second; n++ {
		delay *= 2
	}
	delay += timing.jitter()
	if copied.RetryAfter > delay {
		delay = copied.RetryAfter
	}
	action := ModelRetryWait
	if attempt >= maxAttempts || streamStarted || delay > 30*time.Second || (hasDeadline && !timing.now().Add(delay).Before(deadline)) {
		action = ModelRetryPause
	}
	return &copied, ModelRetryDecision{
		Action:   action,
		Delay:    delay,
		Category: copied.Category,
	}
}

func (a *Agent) failOrPauseModel(ctx context.Context, state State, err error) (graph.Transition[State], error) {
	var failure *attemptFailure
	if errors.As(err, &failure) && !state.TeamBranch {
		state.ModelFailure = &failure.failure
		if a.options.ModelObserver != nil {
			a.options.ModelObserver(state, "required", failure.failure)
		}
		return graph.Wait(state, ModelRecoveryContinuation, modelNode), nil
	}
	var requestErr *publicmodel.RequestError
	if !state.TeamBranch && errors.As(err, &requestErr) {
		state.ModelFailure = &publicmodel.Failure{
			Category:   requestErr.Category,
			StatusCode: requestErr.StatusCode,
			Code:       failureIdentifier(requestErr.Code),
			Parameter:  safeFailureParameter(requestErr.Parameter),
			RequestID:  failureIdentifier(requestErr.RequestID),
		}
		// Format the validated fields without the provider's underlying error.
		err = &publicmodel.RequestError{
			Category:   state.ModelFailure.Category,
			StatusCode: state.ModelFailure.StatusCode,
			Code:       state.ModelFailure.Code,
			Parameter:  state.ModelFailure.Parameter,
		}
	}
	return a.failTask(state, err)
}

// RetryResponse applies the same policy to manual compaction, without graph waits.
func (a *Agent) RetryResponse(ctx context.Context, requester Requester, request model.ModelRequest) (*model.ModelResponse, error) {
	if a.options.Execution.ModelTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.options.Execution.ModelTimeout)
		defer cancel()
	}
	return a.sendModel(ctx, State{Execution: a.options.Execution}, requester, request, nil)
}

func streamFailure(err error) bool {
	var failure *attemptFailure
	return errors.As(err, &failure) && failure.failure.StreamStarted
}

func failureIdentifier(value string) string {
	if len(value) > 256 {
		return ""
	}
	for _, c := range value {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' || c == ':' {
			continue
		}
		return ""
	}
	return value
}
