package core

import (
	"context"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type usageObservation struct {
	manual                  *manualCompaction
	response                *model.ModelResponse
	unsupported             bool
	outputLimit             int64
	prefix                  cachewire.Prefix
	unsent                  bool
	failed                  bool
	usage                   model.ResponseUsage
	modelName               string
	estimate, reservationID int64
}

// Configured once before the first request. Main, streaming and compaction
// requests report the reservation with the measurement that can settle it.
type usageTrackingRequester struct {
	manual          *manualCompaction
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
	return r.invoke(ctx, request, false, nil, r.inner.CreateResponse)
}

func (r *usageTrackingRequester) CompactResponse(ctx context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	compactor, ok := r.inner.(agentloop.CompactionRequester)
	if !ok {
		return nil, model.ErrCompactionUnsupported
	}
	return r.invoke(ctx, request, true, nil, compactor.CompactResponse)
}

func (r *usageTrackingRequester) StreamResponse(ctx context.Context, request model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	streaming, ok := r.inner.(agentloop.StreamingRequester)
	if !ok {
		return r.CreateResponse(ctx, request)
	}
	var meter generationMeter
	attempt := modelruntime.RequestTraceFromContext(ctx).Attempt
	return r.invoke(ctx, request, false, &meter, func(ctx context.Context, req model.ModelRequest) (*model.ModelResponse, error) {
		return streaming.StreamResponse(ctx, req, func(event model.ModelStreamEvent) error {
			meter.observe(r.currentTime(), event)
			event.RequestAttempt = attempt
			if emit == nil {
				return nil
			}
			return emit(event)
		})
	})
}

// Replay precedes reservation. A recovered result has already been metered.
func (r *usageTrackingRequester) invoke(ctx context.Context, request model.ModelRequest, explicit bool, meter *generationMeter, send func(context.Context, model.ModelRequest) (*model.ModelResponse, error)) (*model.ModelResponse, error) {
	if response, err, ok := r.manual.replay(request, explicit); ok {
		return response, err
	}
	request, reservation, err := r.reserveTokens(ctx, request)
	if err != nil {
		return nil, err
	}
	started := r.currentTime()
	response, providerErr := send(ctx, request)
	finished := r.currentTime()
	err = providerErr
	if err == nil && reservation.OutputWasLimited && responseIncompleteForOutputLimit(response) {
		err = modelruntime.ErrTokenBudgetExceeded
	}
	timing := modelruntime.UsageTiming{StartedAt: started, RequestDuration: max(0, finished.Sub(started))}
	if meter != nil {
		timing = meter.timing(started, finished, response)
		if err != nil {
			timing.GenerationDuration = 0
			timing.GenerationTokens = 0
		}
	}
	r.observeUsage(modelruntime.WithUsageTiming(ctx, timing), request, reservation, response, providerErr)
	if r.manual != nil && r.manual.err != nil {
		return nil, errCompactionPending
	}
	return response, err
}

func (r *usageTrackingRequester) observeUsage(ctx context.Context, request model.ModelRequest, reservation storage.TokenReservation, response *model.ModelResponse, err error) {
	if r.observe == nil {
		return
	}
	// An attempted request is still evidence when the connection dies
	// before usage arrives. It cannot settle a reservation.
	o := usageObservation{manual: r.manual, response: response, unsupported: errors.Is(err, model.ErrCompactionUnsupported), modelName: r.modelName, prefix: cachewire.FromContext(ctx), failed: err != nil || !response.Complete()}
	if request.MaxOutputTokens != nil {
		o.outputLimit = *request.MaxOutputTokens
	}
	if response != nil {
		o.usage = response.Usage
	}
	if request.Model != "" {
		o.modelName = request.Model
	}
	var failure *model.RequestError
	if response == nil && errors.As(err, &failure) && failure.Unsent {
		o.unsent = true
		o.reservationID = reservation.ID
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
	if request.MaxOutputTokens != nil && (output <= 0 || *request.MaxOutputTokens < output) {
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
