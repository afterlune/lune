package main

import (
	"context"
	"encoding/json"
	"errors"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
)

const verificationKey = "lune.tokenbench.verification"
const verificationReminder = "No passing test is recorded for the current files in this turn. Review the latest changes against earlier requirements that still apply. Run go test ./... as a standalone command after the last edit. If it fails, inspect the output, correct the issue and rerun the test. If blocked, report what remains unverified."

// A reminder is feedback, never an execution or a verdict. The normal model
// turn must request the test, and the independent judge still checks the
// final submission. Use the execution checkpoint to bound feedback on resume.
type verificationHook struct {
	client    *core.Core
	workspace string
	tests     *testRuns
	trace     *trialTrace
}

// A reminder normally needs a test request and a final answer. Leave room
// for an edit, a test and an answer per later turn, using the most recent
// measured request as a forecast. The store still enforces the hard cap.
func verificationFits(saved core.Session, execution string, later int) bool {
	u := saved.SessionUsage
	if len(saved.UsageRequests) == 0 || u.Requests != u.Measured || u.Unconfirmed != 0 || u.Total >= caseBudget || later < 0 {
		return false
	}
	last := saved.UsageRequests[len(saved.UsageRequests)-1]
	if last.ExecutionID != execution || last.Request != u.Requests || last.Usage.TotalTokens <= 0 || last.Usage.TotalTokens > u.Total {
		return false
	}
	// Each serial request settles at its measured cost before the next
	// reservation. Only one framing margin is outstanding at a time.
	requests := int64(2 + 3*later)
	return last.Usage.TotalTokens <= (caseBudget-u.Total-reservationMargin)/requests
}

func (h *verificationHook) BeforeFinalize(ctx context.Context, in ext.FinalizeInput) (ext.FinalizeDecision, error) {
	if in.ExecutionID == "" || in.SessionID == "" {
		return ext.FinalizeDecision{}, errors.New("missing verification identity")
	}
	if _, sent := in.State[verificationKey]; sent {
		return ext.FinalizeDecision{}, nil
	}
	if err := ctx.Err(); err != nil {
		return ext.FinalizeDecision{}, err
	}
	rev := h.tests.revision(h.workspace)
	if rev == "" {
		// Invalid fixtures fail the independent integrity check.
		return ext.FinalizeDecision{}, nil
	}

	// Reuse the final scorer against this candidate only. Never install a
	// provisional digest in the final submission ledger.
	snapshot := newTestRuns(h.tests.task)
	snapshot.submitted[in.ExecutionID] = rev
	h.tests.mu.Lock()
	for id, test := range h.tests.tested {
		if id[0] == in.ExecutionID {
			snapshot.tested[id] = test
		}
	}
	h.tests.mu.Unlock()
	var result caseReport
	if err := collectEvents(ctx, h.client, in.SessionID, &result, nil, snapshot); err != nil {
		return ext.FinalizeDecision{}, err
	}
	if result.VerifiedTurns == 1 {
		return ext.FinalizeDecision{}, nil
	}
	if h.trace != nil && h.trace.live {
		saved, err := h.client.GetSession(ctx, in.SessionID)
		if err != nil {
			return ext.FinalizeDecision{}, err
		}
		d := h.trace.turn
		if !verificationFits(saved, in.ExecutionID, len(h.tests.task.Turns)-d.Turn) {
			d.ReminderSkipped = true
			return ext.FinalizeDecision{}, nil
		}
	}
	return ext.FinalizeDecision{Action: ext.FinalizeInjectMessage, DeveloperMessage: verificationReminder, StateUpdates: map[string]json.RawMessage{verificationKey: json.RawMessage("true")}}, nil
}
