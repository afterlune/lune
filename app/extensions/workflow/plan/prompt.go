// Package plan supplies Lune's byte-stable Plan mode instructions and helpers.
package plan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/ext"
)

// ExtensionKey names the opaque turn state owned by the Plan extension.
const ExtensionKey = "lune.workflow.plan"

type turnState struct {
	Active bool `json:"active,omitempty"`
}

// TurnExtensions encodes an active Plan turn for core.TurnRequest.Extensions.
func TurnExtensions(active bool) map[string]json.RawMessage {
	if !active {
		return nil
	}
	return map[string]json.RawMessage{ExtensionKey: json.RawMessage(`{"active":true}`)}
}

// IsActive reports whether the execution state requests Plan guidance.
func IsActive(state map[string]json.RawMessage) bool {
	active, _ := DecodeTurnExtensions(state)
	return active
}

// DecodeTurnExtensions validates the Plan payload in an opaque turn extension map.
func DecodeTurnExtensions(state map[string]json.RawMessage) (bool, error) {
	raw := state[ExtensionKey]
	if len(raw) == 0 {
		return false, nil
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return false, errors.New("plan turn extension must be an object")
	}
	var decoded turnState
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return false, fmt.Errorf("decode %s turn extension: %w", ExtensionKey, err)
	}
	return decoded.Active, nil
}

// ModeInstructions is byte-identical to the original kernel planModeInstructions.
const ModeInstructions = "Mode: Plan\n" +
	"Plan the work instead of executing it; stay in Plan mode until explicitly switched out.\n" +
	"First explore with non-mutating reads, searches, and checks to resolve discoverable facts; do not ask what the repository can answer.\n" +
	"Chat your way to a decision-complete plan: stabilize intent (goal, success criteria, scope, constraints, tradeoffs), then implementation details (interfaces, data flow, edge cases, tests).\n" +
	"Bias toward asking over guessing. Call ask_user instead of asking in plain text whenever the request is vague, ambiguous, or conflicts with the repository or earlier user direction; whenever exploration or planning surfaces a new decision, tradeoff, risk, or requirement the user must own; or whenever a high-impact choice cannot be resolved by inspection. Do not present the plan until these answers are resolved.\n" +
	"Ask 1-3 concise questions that materially change the plan, lock an assumption, or choose between meaningful tradeoffs. Offer 2-3 mutually exclusive options with the recommended choice first; do not include an \"Other\" option.\n" +
	"For workspace changes, output a concrete, decision-complete plan in <proposed_plan>...</proposed_plan>. Do not ask \"should I proceed?\". When revising a prior plan, output a complete replacement. For questions, lookups, or diagnosis, answer directly without a plan block."

// Contributor injects ModeInstructions when Plan mode is active for a turn.
type Contributor struct{}

func (c Contributor) Name() string { return "lune.workflow.plan" }

func (c Contributor) ContributeContext(_ context.Context, req ext.ContextRequest) (ext.ContextContribution, error) {
	if !IsActive(req.State) {
		return ext.ContextContribution{}, nil
	}
	return ext.ContextContribution{RuntimeSection: ModeInstructions}, nil
}
