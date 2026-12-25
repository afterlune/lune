package agentloop

import (
	"strconv"
	"strings"

	"github.com/afterlune/lune"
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
	state.Private = lune.PrivateState{}
	state.BufferedPrivate = nil
	return StepResult{State: state, Completed: true}, nil
}

func (a *Agent) continueModel(state State) StepResult {
	return StepResult{State: state}
}

func (a *Agent) finishAgent(state State) (StepResult, error) {
	state.Private = lune.PrivateState{}
	state.BufferedPrivate = nil
	return StepResult{State: state, Completed: true}, nil
}
