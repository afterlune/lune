package agentgraph

import (
	"context"
	"strconv"
	"strings"

	graph "github.com/afterlune/luneGraph"
)

func (a *Agent) requestLead(ctx context.Context, call graph.CallInfo, state State) (graph.Transition[State], error) {
	return a.requestModel(ctx, call, state)
}

func taskInstructions(goal string, _ bool) string {
	var text string
	if goal = strings.TrimSpace(goal); goal != "" {
		text = joinContext(text, "Task goal: "+strconv.Quote(goal))
	}
	return text
}

func (a *Agent) failTask(state State, err error) (graph.Transition[State], error) {
	state.TaskError = err.Error()
	a.options.CacheWire.LogSummary(context.Background(), a.options.Logger)
	return graph.EndExecution(state), nil
}

func (a *Agent) nextModelTransition(state State) graph.Transition[State] {
	return graph.To(state, modelNode)
}

func (a *Agent) finishAgent(state State) (graph.Transition[State], error) {
	a.options.CacheWire.LogSummary(context.Background(), a.options.Logger)
	return graph.EndExecution(state), nil
}
