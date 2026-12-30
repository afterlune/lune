package core

import (
	"context"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type usageObservation struct {
	outputLimit             int64
	prefix                  cachewire.Prefix
	failed                  bool
	usage                   model.ResponseUsage
	modelName               string
	estimate, reservationID int64
}

// Configured once before the first request. Main, streaming and compaction
// requests report the reservation with the measurement that can settle it.
type usageTrackingRequester struct {
	inner           agentloop.Requester
	reserve         func(context.Context, int64, int64) (storage.TokenReservation, bool, error)
	observe         func(context.Context, usageObservation)
	modelName       string
	maxOutputTokens int64
	now             func() time.Time
}

func (r *usageTrackingRequester) currentTime() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *usageTrackingRequester) PromptCacheCapabilities(modelID string) model.PromptCacheCapabilities {
	capability, ok := r.inner.(agentloop.PromptCacheRequester)
	if !ok {
		return model.PromptCacheCapabilities{}
	}
	return capability.PromptCacheCapabilities(modelID)
}

func (r *usageTrackingRequester) CreateResponse(ctx context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	request, reservation, err := r.reserveTokens(ctx, request)
	if err != nil {
		return nil, err
	}
	startedAt := r.currentTime()
	response, err := r.inner.CreateResponse(ctx, request)
	finishedAt := r.currentTime()
	providerErr := err
	if err == nil && reservation.OutputWasLimited && responseIncompleteForOutputLimit(response) {
		err = modelruntime.ErrTokenBudgetExceeded
	}
	timedCtx := modelruntime.WithUsageTiming(ctx, modelruntime.UsageTiming{RequestDuration: max(0, finishedAt.Sub(startedAt))})
	r.observeUsage(timedCtx, request, reservation, response, providerErr)
	return response, err
}

func (r *usageTrackingRequester) CompactResponse(ctx context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	compactor, ok := r.inner.(agentloop.CompactionRequester)
	if !ok {
		return nil, model.ErrCompactionUnsupported
	}
	request, reservation, err := r.reserveTokens(ctx, request)
	if err != nil {
		return nil, err
	}
	startedAt := r.currentTime()
	response, err := compactor.CompactResponse(ctx, request)
	finishedAt := r.currentTime()
	timedCtx := modelruntime.WithUsageTiming(ctx, modelruntime.UsageTiming{RequestDuration: max(0, finishedAt.Sub(startedAt))})
	r.observeUsage(timedCtx, request, reservation, response, err)
	return response, err
}

func (r *usageTrackingRequester) StreamResponse(ctx context.Context, request model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	streaming, ok := r.inner.(agentloop.StreamingRequester)
	if !ok {
		return r.CreateResponse(ctx, request)
	}
	request, reservation, err := r.reserveTokens(ctx, request)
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
	providerErr := err
	if err == nil && reservation.OutputWasLimited && responseIncompleteForOutputLimit(response) {
		err = modelruntime.ErrTokenBudgetExceeded
	}
	timing := meter.timing(startedAt, finishedAt, response)
	if err != nil {
		timing.GenerationDuration = 0
		timing.GenerationTokens = 0
	}
	timedCtx := modelruntime.WithUsageTiming(ctx, timing)
	r.observeUsage(timedCtx, request, reservation, response, providerErr)
	return response, err
}

func (r *usageTrackingRequester) observeUsage(ctx context.Context, request model.ModelRequest, reservation storage.TokenReservation, response *model.ModelResponse, err error) {
	if r.observe == nil {
		return
	}
	// An attempted request is still evidence when the connection dies
	// before usage arrives. It cannot settle a reservation.
	o := usageObservation{modelName: r.modelName, prefix: cachewire.FromContext(ctx), failed: err != nil || !response.Complete()}
	if request.MaxOutputTokens != nil {
		o.outputLimit = *request.MaxOutputTokens
	}
	if response != nil {
		o.usage = response.Usage
	}
	if request.Model != "" {
		o.modelName = request.Model
	}
	if err == nil && response != nil {
		if response.Usage.InputTokens <= 0 {
			o.estimate = modelruntime.EstimateInputTokens(request)
		}
		if response.Usage.TotalTokens > 0 || response.Usage.InputTokens+response.Usage.OutputTokens > 0 {
			o.reservationID = reservation.ID
		}
	}
	r.observe(ctx, o)
}

func (r *usageTrackingRequester) reserveTokens(ctx context.Context, request model.ModelRequest) (model.ModelRequest, storage.TokenReservation, error) {
	if r.reserve == nil {
		return request, storage.TokenReservation{}, nil
	}
	output := r.maxOutputTokens
	if request.MaxOutputTokens != nil {
		output = *request.MaxOutputTokens
	}
	input := max(modelruntime.EstimateInputTokens(request), modelruntime.RequestTraceFromContext(ctx).ReservationFloor)
	reservation, allowed, err := r.reserve(ctx, input, output)
	if err != nil {
		return request, storage.TokenReservation{}, err
	}
	if !allowed {
		return request, storage.TokenReservation{}, modelruntime.ErrTokenBudgetExceeded
	}
	if reservation.OutputLimit > 0 && (request.MaxOutputTokens == nil || reservation.OutputLimit < *request.MaxOutputTokens) {
		limit := reservation.OutputLimit
		request.MaxOutputTokens = &limit
	}
	return request, reservation, nil
}

func responseIncompleteForOutputLimit(response *model.ModelResponse) bool {
	return response != nil && response.Status == "incomplete" && response.IncompleteDetails != nil && response.IncompleteDetails.Reason == "max_output_tokens"
}
