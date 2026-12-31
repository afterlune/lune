package agentloop

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"math/rand/v2"
	"regexp"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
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
	failure model.Failure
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
	trace := modelruntime.RequestTraceFromContext(ctx)
	if trace.ID == "" {
		trace, _ = traceRequest(state, request, state.ExecutionID+":aux:"+cryptorand.Text(), a.permissionMode(state))
	}
	mode := state.Execution.Recovery
	durable := (mode == "safe" || mode == "auto" || mode == "persistent") && state.Execution.ModelMaxAttempts == 0 && a.options.RetryPolicy == nil
	uncertain := state.RetryUncertain
	streamStarted := false
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		trace.Attempt = attempt
		attemptCtx := modelruntime.WithRequestTrace(ctx, trace)
		attemptCtx, cacheWire := a.options.CacheWire.WithAttempt(attemptCtx, a.options.Logger, trace.ID, trace.Attempt, string(modelruntime.UsagePurposeFromContext(ctx)), threadCacheID(state))
		reasoning := ""
		if request.Reasoning != nil {
			reasoning = request.Reasoning.Effort
		}
		cacheWire.SetIdentity(state.Provider, request.Model, state.Protocol, reasoning)
		a.options.Logger.InfoContext(ctx, "model request attempt", "session_run_id", state.RunID, "execution_id", state.ExecutionID, "agent_id", state.AgentID, "request_id", trace.ID, "attempt", attempt, "instructions_hash", trace.Instructions, "tools_hash", trace.Tools, "history_hash", trace.History, "local_changes", trace.Changes)
		var response *model.ModelResponse
		var err error
		if streaming, ok := requester.(StreamingRequester); ok && emit != nil {
			response, err = modeltransport.WatchStream(attemptCtx, func(callCtx context.Context, progress func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
				return streaming.StreamResponse(callCtx, request, progress)
			}, func(event model.ModelStreamEvent) error {
				streamStarted = true
				event.RequestAttempt = attempt
				return emit(event)
			})
		} else {
			response, err = requester.CreateResponse(attemptCtx, request)
		}
		cacheWire.LogUsage(attemptCtx, response)
		// A budget denial requires a larger allowance. Provider retry
		// policies must never spend another attempt on the same limit.
		if errors.Is(err, modelruntime.ErrTokenBudgetExceeded) {
			return response, err
		}
		// A provider can return valid-looking calls in a partial response.
		// This is never eligible for automatic retry or for dispatch.
		if response != nil && response.Status != "failed" && !response.Complete() && (err == nil || response.Status == "incomplete" || response.IncompleteDetails != nil) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			cause := &model.RequestError{Category: model.ErrorProtocol, Code: "incomplete_response"}
			if response.IncompleteDetails != nil && response.IncompleteDetails.Reason == "max_output_tokens" {
				cause.Code = "max_output_tokens"
			}
			return response, &attemptFailure{failure: model.Failure{Category: cause.Category, Code: cause.Code, Attempts: attempt, StreamStarted: streamStarted}, cause: cause}
		}
		if err == nil && response != nil && response.Status == "failed" {
			if response.Error != nil {
				err = modeltransport.ResponseFailure(response.Error)
			} else {
				err = &model.RequestError{Category: model.ErrorUnknown}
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
			var policyReqErr *model.RequestError
			if requestErr != nil {
				copied := *requestErr
				policyReqErr = &copied
			}
			identity := publictool.CallIdentityFromContext(ctx)
			custom := a.options.RetryPolicy.EvaluateRetry(ctx, ModelRetryInput{
				SessionID:       identity.SessionID,
				ExecutionID:     state.ExecutionID,
				AgentID:         state.AgentID,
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
		manual := requestErr != nil && (requestErr.Category == model.ErrorAuthentication || requestErr.Category == model.ErrorQuota)
		if durable && requestErr != nil && (requestErr.Ambiguous || manual) {
			decision.Action = ModelRetryPause
		}
		if decision.Action == ModelRetryFail {
			return nil, err
		}
		var effectiveReqErr model.RequestError
		if requestErr != nil {
			effectiveReqErr = *requestErr
		} else {
			effectiveReqErr = model.RequestError{Category: model.ErrorUnknown, Cause: err}
		}
		if decision.Category != "" {
			effectiveReqErr.Category = decision.Category
		}
		if effectiveReqErr.Category == "" {
			effectiveReqErr.Category = model.ErrorUnknown
		}
		effectiveReqErr.Code = failureIdentifier(effectiveReqErr.Code)
		effectiveReqErr.RequestID = failureIdentifier(effectiveReqErr.RequestID)
		if decision.Action == ModelRetryWait && hasDeadline && !timing.now().Add(decision.Delay).Before(deadline) {
			decision.Action = ModelRetryPause
		}
		failure := model.Failure{
			Category:       effectiveReqErr.Category,
			StatusCode:     effectiveReqErr.StatusCode,
			Code:           effectiveReqErr.Code,
			Parameter:      safeFailureParameter(effectiveReqErr.Parameter),
			RequestID:      effectiveReqErr.RequestID,
			Attempts:       attempt,
			StreamStarted:  streamStarted,
			RetryNotBefore: timing.now().Add(decision.Delay),
		}
		if durable {
			total := state.RetryAttempts + attempt
			if !manual && !effectiveReqErr.Unsent && effectiveReqErr.Category != model.ErrorRateLimit && (effectiveReqErr.StatusCode != 503 || streamStarted) {
				uncertain++
			}
			failure.Unsent = effectiveReqErr.Unsent
			failure.Source = state.Execution.RecoverySource
			failure.Attempts, failure.Uncertain, failure.Mode = total, uncertain, mode
			if effectiveReqErr.RetryAfter > 0 {
				failure.ServerUntil = timing.now().Add(effectiveReqErr.RetryAfter)
			}
			blocked := manual || mode == "safe" && uncertain > 0 || mode == "auto" && uncertain >= 3
			if blocked || total >= 3 || decision.Action == ModelRetryPause {
				decision.Action = ModelRetryPause
				failure.Automatic = !blocked
				if !blocked {
					delay := min(300*time.Second, 5*time.Second<<min(6, max(0, total-3)))
					failure.RetryNotBefore = timing.now().Add(min(5*time.Minute, delay+timing.jitter()))
					if failure.ServerUntil.After(failure.RetryNotBefore) {
						failure.RetryNotBefore = failure.ServerUntil
					}
				}
			}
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

func defaultRetryDecision(err error, attempt, maxAttempts int, streamStarted bool, timing *retryTiming, deadline time.Time, hasDeadline bool) (*model.RequestError, ModelRetryDecision) {
	var requestErr *model.RequestError
	if !errors.As(err, &requestErr) {
		if errors.Is(err, context.DeadlineExceeded) {
			requestErr = &model.RequestError{Category: model.ErrorTimeout, Cause: err}
		} else if streamStarted {
			requestErr = &model.RequestError{Category: model.ErrorProtocol, Cause: err}
		} else {
			return nil, ModelRetryDecision{Action: ModelRetryFail}
		}
	}
	copied := *requestErr
	copied.Code = failureIdentifier(copied.Code)
	copied.RequestID = failureIdentifier(copied.RequestID)
	if !copied.Retryable() {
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

func (a *Agent) failOrPauseModel(ctx context.Context, state State, err error) (StepResult, error) {
	// Automatic summaries and main requests share the execution budget.
	// Leave the checkpoint intact even when a compactor wrapped the error.
	if errors.Is(err, modelruntime.ErrTokenBudgetExceeded) {
		return StepResult{State: state, Wait: TokenBudgetContinuation}, nil
	}
	if ctx.Err() != nil {
		return StepResult{}, err
	}
	var failure *attemptFailure
	if errors.As(err, &failure) {
		state.ModelFailure = &failure.failure
		if a.options.ModelObserver != nil {
			a.options.ModelObserver(state, "required", failure.failure)
		}
		return StepResult{State: state, Wait: ModelRecoveryContinuation}, nil
	}
	var requestErr *model.RequestError
	if errors.As(err, &requestErr) {
		state.ModelFailure = &model.Failure{
			Category:   requestErr.Category,
			StatusCode: requestErr.StatusCode,
			Code:       failureIdentifier(requestErr.Code),
			Parameter:  safeFailureParameter(requestErr.Parameter),
			RequestID:  failureIdentifier(requestErr.RequestID),
		}
		// Format the validated fields without the provider's underlying error.
		err = &model.RequestError{
			Category:   state.ModelFailure.Category,
			StatusCode: state.ModelFailure.StatusCode,
			Code:       state.ModelFailure.Code,
			Parameter:  state.ModelFailure.Parameter,
		}
	}
	return a.failTask(state, err)
}

// RetryResponse applies the same policy to manual compaction, without execution waits.
func (a *Agent) RetryResponse(ctx context.Context, requester Requester, request model.ModelRequest) (*model.ModelResponse, error) {
	ctx, cancel := a.manualRequestContext(ctx)
	defer cancel()
	return a.sendModel(ctx, State{Execution: a.options.Execution}, requester, request, nil)
}

func (a *Agent) manualRequestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if timeout := a.options.Execution.ModelTimeout; timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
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
