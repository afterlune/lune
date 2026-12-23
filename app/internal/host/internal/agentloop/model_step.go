package agentloop

import (
	"context"
	"strconv"
	"strings"
)

func taskInstructions(goal string) string {
	var text string
	if goal = strings.TrimSpace(goal); goal != "" {
		text = joinContext(text, "Task goal: "+strconv.Quote(goal))
	}
	return text
}

func (a *Agent) failTask(state State, err error) (StepResult, error) {
	state.TaskError = err.Error()
	a.options.CacheWire.LogSummary(context.Background(), a.options.Logger)
	return StepResult{State: state, Completed: true}, nil
}

func (a *Agent) continueModel(state State) StepResult {
	return StepResult{State: state}
}

func (a *Agent) finishAgent(state State) (StepResult, error) {
	a.options.CacheWire.LogSummary(context.Background(), a.options.Logger)
	return StepResult{State: state, Completed: true}, nil
}
