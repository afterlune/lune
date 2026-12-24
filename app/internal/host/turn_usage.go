package core

import (
	"context"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/model"
)

type UsageTrackingRequester struct {
	inner           agentloop.Requester
	mu              sync.RWMutex
	observer        func(model.ResponseUsage, string, string, string, string, int64)
	contextObserver func(context.Context, model.ResponseUsage, string, string, string, string, int64)
	agentID         string
	profile         string
	providerName    string
	modelName       string
	maxOutputTokens int64
	now             func() time.Time
}

func (r *UsageTrackingRequester) currentTime() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *UsageTrackingRequester) PromptCacheCapabilities(modelID string) model.PromptCacheCapabilities {
	capability, ok := r.inner.(agentloop.PromptCacheRequester)
	if !ok {
		return model.PromptCacheCapabilities{}
	}
	return capability.PromptCacheCapabilities(modelID)
}

func (r *UsageTrackingRequester) CreateResponse(ctx context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	request, reservation, budgetLimited, err := r.reserveTokens(ctx, request)
	if err != nil {
		return nil, err
	}
	startedAt := r.currentTime()
	response, err := r.inner.CreateResponse(ctx, request)
	finishedAt := r.currentTime()
	r.settleTokens(ctx, reservation, response, err)
	if err == nil && budgetLimited && responseIncompleteForOutputLimit(response) {
		err = modelruntime.ErrTokenBudgetExceeded
	}
	timedCtx := modelruntime.WithUsageTiming(ctx, modelruntime.UsageTiming{RequestDuration: max(0, finishedAt.Sub(startedAt))})
	r.observeUsage(timedCtx, request, response, err)
	return response, err
}

func (r *UsageTrackingRequester) CompactResponse(ctx context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	compactor, ok := r.inner.(agentloop.CompactionRequester)
	if !ok {
		return nil, model.ErrCompactionUnsupported
	}
	request, reservation, _, err := r.reserveTokens(ctx, request)
	if err != nil {
		return nil, err
	}
	startedAt := r.currentTime()
	response, err := compactor.CompactResponse(ctx, request)
	finishedAt := r.currentTime()
	r.settleTokens(ctx, reservation, response, err)
	timedCtx := modelruntime.WithUsageTiming(ctx, modelruntime.UsageTiming{RequestDuration: max(0, finishedAt.Sub(startedAt))})
	r.observeUsage(timedCtx, request, response, err)
	return response, err
}

func (r *UsageTrackingRequester) StreamResponse(ctx context.Context, request model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	streaming, ok := r.inner.(agentloop.StreamingRequester)
	if !ok {
		return r.CreateResponse(ctx, request)
	}
	request, reservation, budgetLimited, err := r.reserveTokens(ctx, request)
	if err != nil {
		return nil, err
	}
	var meter generationMeter
	attempt := modelruntime.RequestTraceFromContext(ctx).Attempt
	startedAt := r.currentTime()
	response, err := streaming.StreamResponse(ctx, request, func(event model.ModelStreamEvent) error {
		meter.observe(r.currentTime(), event)
		event.RequestAttempt = attempt
		if emit == nil {
			return nil
		}
		return emit(event)
	})
	finishedAt := r.currentTime()
	r.settleTokens(ctx, reservation, response, err)
	if err == nil && budgetLimited && responseIncompleteForOutputLimit(response) {
		err = modelruntime.ErrTokenBudgetExceeded
	}
	timing := meter.timing(startedAt, finishedAt, response)
	if err != nil {
		timing.GenerationDuration = 0
		timing.GenerationTokens = 0
	}
	timedCtx := modelruntime.WithUsageTiming(ctx, timing)
	r.observeUsage(timedCtx, request, response, err)
	return response, err
}

func (r *UsageTrackingRequester) observeUsage(ctx context.Context, request model.ModelRequest, response *model.ModelResponse, err error) {
	if response == nil || err != nil && response.Usage == (model.ResponseUsage{}) {
		return
	}
	r.mu.RLock()
	observer := r.observer
	contextObserver := r.contextObserver
	modelName := r.modelName
	r.mu.RUnlock()
	if request.Model != "" {
		modelName = request.Model
	}
	estimatedInputTokens := int64(0)
	if err == nil && response.Usage.InputTokens <= 0 {
		estimatedInputTokens = modelruntime.EstimateInputTokens(request)
	}
	if contextObserver != nil {
		contextObserver(ctx, response.Usage, r.agentID, r.profile, r.providerName, modelName, estimatedInputTokens)
	} else if observer != nil {
		observer(response.Usage, r.agentID, r.profile, r.providerName, modelName, estimatedInputTokens)
	}
}

type TokenBudgetReservation struct {
	ID               int64
	OutputLimit      int64
	OutputWasLimited bool
}

// TokenBudget reserves requests atomically across all agents in one execution.
// A reservation not settled with measured usage remains charged in full.
type TokenBudget interface {
	Reserve(context.Context, int64, int64) (TokenBudgetReservation, bool, error)
	Settle(context.Context, int64, int64) error
}

type tokenBudgetContextKey struct{}

func WithTokenBudget(ctx context.Context, budget TokenBudget) context.Context {
	return context.WithValue(ctx, tokenBudgetContextKey{}, budget)
}

func tokenBudgetFromContext(ctx context.Context) TokenBudget {
	budget, _ := ctx.Value(tokenBudgetContextKey{}).(TokenBudget)
	return budget
}

func (r *UsageTrackingRequester) reserveTokens(ctx context.Context, request model.ModelRequest) (model.ModelRequest, TokenBudgetReservation, bool, error) {
	budget := tokenBudgetFromContext(ctx)
	if budget == nil {
		return request, TokenBudgetReservation{}, false, nil
	}
	r.mu.RLock()
	maxOutputTokens := r.maxOutputTokens
	r.mu.RUnlock()
	requestedOutput := maxOutputTokens
	if request.MaxOutputTokens != nil {
		requestedOutput = *request.MaxOutputTokens
	}
	reservation, allowed, err := budget.Reserve(ctx, modelruntime.EstimateInputTokens(request), requestedOutput)
	if err != nil {
		return request, TokenBudgetReservation{}, false, err
	}
	if !allowed {
		return request, TokenBudgetReservation{}, false, modelruntime.ErrTokenBudgetExceeded
	}
	if reservation.OutputLimit > 0 && (request.MaxOutputTokens == nil || reservation.OutputLimit < *request.MaxOutputTokens) {
		limit := reservation.OutputLimit
		request.MaxOutputTokens = &limit
	}
	return request, reservation, reservation.OutputWasLimited, nil
}

func (r *UsageTrackingRequester) settleTokens(ctx context.Context, reservation TokenBudgetReservation, response *model.ModelResponse, err error) {
	if reservation.ID == 0 || err != nil || response == nil {
		return
	}
	usage := response.Usage
	actual := usage.TotalTokens
	if actual <= 0 {
		actual = usage.InputTokens + usage.OutputTokens
	}
	if actual <= 0 {
		return
	}
	if budget := tokenBudgetFromContext(ctx); budget != nil {
		// A failed settlement leaves the durable reservation charged in full.
		_ = budget.Settle(ctx, reservation.ID, actual)
	}
}

func responseIncompleteForOutputLimit(response *model.ModelResponse) bool {
	return response != nil && response.Status == "incomplete" && response.IncompleteDetails != nil && response.IncompleteDetails.Reason == "max_output_tokens"
}

func (r *UsageTrackingRequester) SetUsageObserver(observer func(model.ResponseUsage)) {
	if observer == nil {
		r.SetAgentUsageObserver(nil)
		return
	}
	r.SetAgentUsageObserver(func(usage model.ResponseUsage, _ string, _ string, _ string, _ string, _ int64) {
		observer(usage)
	})
}

func (r *UsageTrackingRequester) SetAgentUsageObserver(observer func(model.ResponseUsage, string, string, string, string, int64)) {
	r.mu.Lock()
	r.observer = observer
	r.contextObserver = nil
	r.mu.Unlock()
}

func (r *UsageTrackingRequester) SetContextAgentUsageObserver(observer func(context.Context, model.ResponseUsage, string, string, string, string, int64)) {
	r.mu.Lock()
	r.contextObserver = observer
	r.observer = nil
	r.mu.Unlock()
}

func (r *turnContext) SetUsageObserver(observer func(model.ResponseUsage)) {
	if r.requester != nil {
		r.requester.SetUsageObserver(observer)
	}
}

func NewUsageTrackingRequester(inner agentloop.Requester, agentID, profile, providerName, modelName string) *UsageTrackingRequester {
	return &UsageTrackingRequester{inner: inner, agentID: agentID, profile: profile, providerName: providerName, modelName: modelName}
}

func (r *UsageTrackingRequester) SetMaxOutputTokens(maxOutputTokens int64) {
	r.mu.Lock()
	r.maxOutputTokens = maxOutputTokens
	r.mu.Unlock()
}
