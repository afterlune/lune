package core

import (
	"context"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type tokenBudgetProbeRequester struct {
	response *model.ModelResponse
	err      error
	request  model.ModelRequest
}

func (r *tokenBudgetProbeRequester) CreateResponse(_ context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	r.request = request
	return r.response, r.err
}

type tokenBudgetProbe struct {
	reservation storage.TokenReservation
	allowed     bool
	reserveErr  error
	reservedIn  int64
	reservedOut int64
	settledID   int64
	settled     int64
	settleCalls int
}

func (b *tokenBudgetProbe) Reserve(_ context.Context, input, output int64) (storage.TokenReservation, bool, error) {
	b.reservedIn, b.reservedOut = input, output
	return b.reservation, b.allowed, b.reserveErr
}

func (b *tokenBudgetProbe) observe(_ context.Context, o usageObservation) {
	if o.reservationID != 0 {
		b.settledID, b.settled, b.settleCalls = o.reservationID, o.usage.TotalTokens, b.settleCalls+1
	}
}

func TestUsageTrackingRequesterCapsOutputAndPausesOnBudgetIncomplete(t *testing.T) {
	requester := &tokenBudgetProbeRequester{response: &model.ModelResponse{
		Status: "incomplete", IncompleteDetails: &model.IncompleteDetails{Reason: "max_output_tokens"},
		Usage: model.ResponseUsage{InputTokens: 40, OutputTokens: 10, TotalTokens: 50},
	}}
	budget := &tokenBudgetProbe{reservation: storage.TokenReservation{ID: 7, OutputLimit: 20, OutputWasLimited: true}, allowed: true}
	tracked := &usageTrackingRequester{inner: requester, modelName: "model"}
	tracked.maxOutputTokens = 1000
	tracked.reserve, tracked.observe = budget.Reserve, budget.observe
	request := model.ModelRequest{Input: model.NewResponseInputText("this is a request")}
	response, err := tracked.CreateResponse(t.Context(), request)
	if !errors.Is(err, modelruntime.ErrTokenBudgetExceeded) || response == nil {
		t.Fatalf("CreateResponse = (%#v, %v), want incomplete response and token budget pause", response, err)
	}
	if requester.request.MaxOutputTokens == nil || *requester.request.MaxOutputTokens != 20 {
		t.Fatalf("provider output limit = %v, want 20", requester.request.MaxOutputTokens)
	}
	if budget.reservedIn != modelruntime.EstimateInputTokens(request) || budget.reservedOut != 1000 {
		t.Fatalf("reservation request = input %d/output %d", budget.reservedIn, budget.reservedOut)
	}
	if budget.settleCalls != 1 || budget.settledID != 7 || budget.settled != 50 {
		t.Fatalf("settled reservation = id %d, usage %d, calls %d", budget.settledID, budget.settled, budget.settleCalls)
	}
}

func TestUsageTrackingRequesterKeepsReservationWithoutCertainUsage(t *testing.T) {
	for _, test := range []struct {
		name     string
		response *model.ModelResponse
		err      error
	}{
		{name: "missing usage", response: &model.ModelResponse{Status: "completed"}},
		{name: "ambiguous outcome", response: &model.ModelResponse{Usage: model.ResponseUsage{TotalTokens: 3}}, err: errors.New("connection lost")},
	} {
		t.Run(test.name, func(t *testing.T) {
			budget := &tokenBudgetProbe{reservation: storage.TokenReservation{ID: 9, OutputLimit: 10}, allowed: true}
			tracked := &usageTrackingRequester{inner: &tokenBudgetProbeRequester{response: test.response, err: test.err}, modelName: "model"}
			tracked.reserve, tracked.observe = budget.Reserve, budget.observe
			_, _ = tracked.CreateResponse(t.Context(), model.ModelRequest{Input: model.NewResponseInputText("call")})
			if budget.settleCalls != 0 {
				t.Fatalf("settled uncertain reservation %d times", budget.settleCalls)
			}
		})
	}
}

var _ agentloop.Requester = (*tokenBudgetProbeRequester)(nil)

func TestMeasuredFloorPreventsUnfundedCall(t *testing.T) {
	called := false
	req := &usageTrackingRequester{inner: &tokenBudgetProbeRequester{}, reserve: func(_ context.Context, in, out int64) (storage.TokenReservation, bool, error) {
		called = true
		if in < 11287 {
			t.Fatalf("reserved %d for an already measured 11287-token prefix", in)
		}
		return storage.TokenReservation{}, in < 9765, nil
	}}
	ctx := modelruntime.WithRequestTrace(t.Context(), modelruntime.RequestTrace{ReservationFloor: 11287})
	if _, err := req.CreateResponse(ctx, model.ModelRequest{Input: model.NewResponseInputText("local estimate")}); !called || !errors.Is(err, modelruntime.ErrTokenBudgetExceeded) {
		t.Fatal(err)
	}
}
