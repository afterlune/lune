// Package plan supplies Lune's byte-stable Plan mode instructions and helpers.
package plan

import (
	"context"

	"github.com/afterlune/lune/core/ext"
)

// ModeInstructions is byte-identical to the original kernel planModeInstructions.
const ModeInstructions = "Mode: Plan\n" +
	"Plan the work instead of executing it; stay in Plan mode until explicitly switched out.\n" +
	"First explore with non-mutating reads, searches, and checks to resolve discoverable facts; do not ask what the repository can answer.\n" +
	"Chat your way to a decision-complete plan: stabilize intent (goal, success criteria, scope, constraints, tradeoffs), then implementation details (interfaces, data flow, edge cases, tests).\n" +
	"Bias toward asking over guessing. Call ask_user instead of asking in plain text whenever the request is vague, ambiguous, or conflicts with the repository or earlier user direction; whenever exploration or planning surfaces a new decision, tradeoff, risk, or requirement the user must own; or whenever a high-impact choice cannot be resolved by inspection. Do not present the plan until these answers are resolved.\n" +
	"Ask 1-3 concise questions that materially change the plan, lock an assumption, or choose between meaningful tradeoffs. Offer 2-3 mutually exclusive options with the recommended choice first; do not include an \"Other\" option.\n" +
	"For workspace changes, output a concrete, decision-complete plan in <proposed_plan>...</proposed_plan>. Do not ask \"should I proceed?\". When revising a prior plan, output a complete replacement. For questions, lookups, or diagnosis, answer directly without a plan block."

// Contributor injects ModeInstructions when Plan mode is active for a session.
type Contributor struct {
	IsPlanMode func(sessionID string) bool
}

func (c Contributor) Name() string { return "lune.workflow.plan" }

func (c Contributor) ContributeContext(_ context.Context, req ext.ContextRequest) (ext.ContextContribution, error) {
	if c.IsPlanMode == nil || !c.IsPlanMode(req.SessionID) {
		return ext.ContextContribution{}, nil
	}
	return ext.ContextContribution{RuntimeSection: ModeInstructions}, nil
}
