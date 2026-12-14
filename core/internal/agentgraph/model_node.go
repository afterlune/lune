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
	"Stay in Plan mode until the mode is explicitly switched out; imperative requests to implement changes mean plan the implementation, not execute it.\n" +
	"Allowed: non-mutating exploration, inspection, and verification (including read-only or dry-run commands, static analysis, and checks that do not edit repo-tracked files).\n" +
	"Not allowed: editing or writing workspace files, running formatters, codegen, or migrations that rewrite tracked files, or side-effectful commands that carry out the plan.\n" +
	"Explore the environment first to resolve discoverable facts before asking user questions via ask_user.\n" +
	"For workspace changes, provide a concrete, decision-complete plan in <proposed_plan>...</proposed_plan>. For questions, lookups or diagnosis, answer directly without a plan block."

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
