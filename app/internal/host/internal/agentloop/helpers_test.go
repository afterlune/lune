package agentloop

import (
	"context"
	"github.com/afterlune/lune/app/internal/host/internal/model"
)

func newTestAgent(requester Requester, tools model.ToolExecutor) (*Agent, error) {
	return NewWithOptions(requester, tools, AgentOptions{
		ID: "lead", Name: "Lead",
	})
}

func (a *Agent) startTestTurn(ctx context.Context, runID string, history, input *model.ResponseInput, taskOptions TaskOptions, store Checkpoints, options Options) (Result, error) {
	return a.StartWithTranscript(ctx, runID, history, history, input, taskOptions, store, options)
}
