package commands

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/afterlune/lune/app/internal/host/ext"
	modeltransport "github.com/afterlune/lune/app/internal/host/model/transport"
)

// StateKeyAttempts tracks how many times an agent attempted to finalize while
// foreground commands were still running in the current execution.
const StateKeyAttempts = "lune.command.finalize_attempts"

// WaitKindCompletion is the external_wait kind emitted when an agent submits a
// final answer twice while commands are still running.
const WaitKindCompletion = "command_completion"

// RunningCommandsReminder is byte-identical to the original kernel reminder.
const RunningCommandsReminder = modeltransport.CommandPrefix + "Commands are still running. Wait with command_status or stop them with command_stop before answering."

// FinalizeHook prevents an agent from returning a final answer while its
// foreground commands are still running (reminding once, suspending on attempt 2).
type FinalizeHook struct {
	Manager *Manager
}

// NewFinalizeHook constructs a BeforeFinalizeHook bound to manager.
func NewFinalizeHook(manager *Manager) *FinalizeHook {
	return &FinalizeHook{Manager: manager}
}

func (h *FinalizeHook) BeforeFinalize(ctx context.Context, input ext.FinalizeInput) (ext.FinalizeDecision, error) {
	if h == nil || h.Manager == nil || !h.Manager.Active(input.ExecutionID, input.AgentID) {
		return ext.FinalizeDecision{Action: ext.FinalizeAccept}, nil
	}
	attempts := 0
	if raw := input.State[StateKeyAttempts]; len(raw) > 0 {
		_ = json.Unmarshal(raw, &attempts)
	}
	attempts++
	encodedAttempts, _ := json.Marshal(attempts)
	updates := map[string]json.RawMessage{StateKeyAttempts: encodedAttempts}

	if attempts >= 2 {
		if err := h.Manager.StopScope(ctx, input.ExecutionID, input.AgentID); err != nil {
			return ext.FinalizeDecision{}, err
		}
		meta, _ := json.Marshal(map[string]string{
			"tool":     "command",
			"attempts": strconv.Itoa(attempts),
		})
		return ext.FinalizeDecision{
			Action:       ext.FinalizeSuspend,
			WaitID:       input.ExecutionID + ":running_commands",
			WaitKind:     WaitKindCompletion,
			WaitReason:   "The agent twice submitted a final answer while commands were running. Commands were stopped; recover to inspect their results and continue.",
			WaitMetadata: meta,
			StateUpdates: updates,
		}, nil
	}
	return ext.FinalizeDecision{
		Action:           ext.FinalizeInjectMessage,
		DeveloperMessage: RunningCommandsReminder,
		StateUpdates:     updates,
	}, nil
}
