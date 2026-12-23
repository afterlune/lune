package runtime

import (
	"context"

	"github.com/afterlune/lune/app/internal/host/internal/agentruntime"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type executionTokenBudget struct {
	store       storage.TokenBudgetStore
	executionID string
}

func (b *executionTokenBudget) Reserve(ctx context.Context, estimatedInput, requestedOutput int64) (agentruntime.TokenBudgetReservation, bool, error) {
	reservation, allowed, err := b.store.ReserveExecutionTokens(ctx, b.executionID, estimatedInput, requestedOutput)
	if err != nil || !allowed {
		return agentruntime.TokenBudgetReservation{}, allowed, err
	}
	return agentruntime.TokenBudgetReservation{
		ID: reservation.ID, OutputLimit: reservation.OutputLimit, OutputWasLimited: reservation.OutputWasLimited,
	}, true, nil
}

func (b *executionTokenBudget) Settle(ctx context.Context, reservationID, actualTokens int64) error {
	return b.store.SettleExecutionTokens(ctx, b.executionID, reservationID, actualTokens)
}
