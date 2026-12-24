// Package plan supplies Lune's byte-stable Plan mode instructions and helpers.
package plan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	return decodeTurn(state[ExtensionKey])
}

func decodeTurn(raw json.RawMessage) (bool, error) {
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

// ModeInstructions applies only while present in the latest runtime snapshot.
const ModeInstructions = "Task mode: Plan\n" +
	"Inspect and plan without making changes.\n" +
	"Clarify material decisions that cannot be resolved by inspection.\n" +
	"For workspace changes, return a concrete, decision-complete plan in <proposed_plan>...</proposed_plan>. Revisions replace the entire plan. For questions, lookups or diagnosis, answer directly without a plan block."

// Contributor injects ModeInstructions when Plan mode is active for a turn.
type Contributor struct{}

func (c Contributor) Name() string { return "lune.workflow.plan" }

func (c Contributor) ContributeContext(_ context.Context, req ext.ContextRequest) (ext.ContextContribution, error) {
	if !IsActive(req.State) {
		return ext.ContextContribution{}, nil
	}
	text := ModeInstructions
	if slices.Contains(req.VisibleTools, "ask_user") {
		text += "\nUse ask_user for unresolved material decisions."
	}
	return ext.ContextContribution{RuntimeSection: text}, nil
}
