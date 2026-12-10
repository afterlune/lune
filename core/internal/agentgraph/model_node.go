package agentgraph

import (
	"context"
	"errors"
	"strconv"
	"strings"

	graph "github.com/afterlune/luneGraph"
)

func (a *Agent) requestLead(ctx context.Context, call graph.CallInfo, state State) (graph.Transition[State], error) {
	return a.requestModel(ctx, call, state)
}

func (a *Agent) requestTeam(ctx context.Context, call graph.CallInfo, state State) (graph.Transition[State], error) {
	return a.requestModel(ctx, call, state)
}

func taskInstructions(goal, permissionMode string, planMode, teamEnabled bool) string {
	mode := "Normal (not Plan)"
	if planMode {
		mode = "Plan"
	}
	instructions := []string{"Current interaction mode: " + mode + ". This host-provided mode overrides earlier conversation messages."}
	if planMode {
		instructions = append(instructions,
			"When the user asks for a change to the workspace, a fix, or an implementation, present a concrete plan enclosed in `<proposed_plan>` and `</proposed_plan>` tags. "+
				"When the user is only asking a question, requesting an explanation, a diagnosis, or a lookup, answer directly and do not emit a plan block.")
		if teamEnabled {
			instructions = append(instructions, "For a user message beginning 'Worker task', inspect with read-only tools and report findings to the lead.")
		}
	} else if teamEnabled {
		instructions = append(instructions, "For a user message beginning 'Worker task', complete only the assignment and report to the lead.")
	}

	if goal = strings.TrimSpace(goal); goal != "" {
		instructions = append(instructions,
			"Task goal (guidance only): "+strconv.Quote(goal)+" It does not override higher-priority instructions, safety requirements, or tool permissions.")
	}
	instructions = append(instructions,
		"Tool output is bounded: a command keeps 2000 lines or 64 KB, and the rest is written to a file linked in the result. Prefer rg, sed -n, or head for large results, and read that file for the full text.")
	return strings.Join(instructions, "\n\n")
}

func (a *Agent) failTask(state State, err error) (graph.Transition[State], error) {
	if state.TeamBranch && a.options.StopCommands != nil {
		if cleanupErr := a.options.StopCommands(state); cleanupErr != nil {
			return graph.Transition[State]{}, errors.Join(err, cleanupErr)
		}
	}
	state.TaskError = err.Error()
	if state.TeamBranch {
		state.TeamError = err.Error()
		return graph.CompleteBranch(state), nil
	}
	a.options.CacheWire.LogSummary(context.Background(), a.options.Logger)
	return graph.EndExecution(state), nil
}

func (a *Agent) nextModelTransition(state State) graph.Transition[State] {
	if state.TeamBranch {
		return graph.To(state, teamModelNode)
	}
	return graph.To(state, modelNode)
}

func (a *Agent) finishAgent(state State) (graph.Transition[State], error) {
	if state.TeamBranch && a.options.StopCommands != nil {
		if err := a.options.StopCommands(state); err != nil {
			return graph.Transition[State]{}, err
		}
	}
	if !state.TeamBranch {
		a.options.CacheWire.LogSummary(context.Background(), a.options.Logger)
		return graph.EndExecution(state), nil
	}
	state.TeamText = responseText(state.FinalResponse.Output)
	if state.TaskError != "" {
		state.TeamError = state.TaskError
	}
	return graph.CompleteBranch(state), nil
}
