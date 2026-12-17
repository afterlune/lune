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

const planModeInstructions = "Mode: Plan\n" +
	"Plan the work instead of executing it; stay in Plan mode until explicitly switched out.\n" +
	"First explore with non-mutating reads, searches, and checks to resolve discoverable facts; do not ask what the repository can answer.\n" +
	"Chat your way to a decision-complete plan: stabilize intent (goal, success criteria, scope, constraints, tradeoffs), then implementation details (interfaces, data flow, edge cases, tests).\n" +
	"Bias toward asking over guessing. Call ask_user instead of asking in plain text whenever the request is vague, ambiguous, or conflicts with the repository or earlier user direction; whenever exploration or planning surfaces a new decision, tradeoff, risk, or requirement the user must own; or whenever a high-impact choice cannot be resolved by inspection. Do not present the plan until these answers are resolved.\n" +
	"Ask 1-3 concise questions that materially change the plan, lock an assumption, or choose between meaningful tradeoffs. Offer 2-3 mutually exclusive options with the recommended choice first; do not include an \"Other\" option.\n" +
	"For workspace changes, output a concrete, decision-complete plan in <proposed_plan>...</proposed_plan>. Do not ask \"should I proceed?\". When revising a prior plan, output a complete replacement. For questions, lookups, or diagnosis, answer directly without a plan block."

func taskInstructions(goal string, planMode bool) string {
	var text string
	if planMode {
		text = planModeInstructions
	}
	if goal = strings.TrimSpace(goal); goal != "" {
		text = joinContext(text, "Task goal: "+strconv.Quote(goal))
	}
	return text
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
