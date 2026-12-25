package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// ResumeAdmission replaces the exact queue row observed while intersecting
// permission limits. A missing row is allowed only for a detached checkpoint.
type ResumeAdmission struct {
	Expected  CheckpointRef
	Workspace string
	Wait      string
	Previous  *QueuedTurn
	Turn      QueuedTurn
	Event     json.RawMessage
	Reply     *ResumeInput
	// Grant is a pure change to the session's approvals and path grants.
	Grant func(json.RawMessage) (json.RawMessage, error)
}

func (a ResumeAdmission) Validate(payload []byte, current *QueuedTurn) error {
	ref, q := a.Expected, a.Turn
	if !ref.Valid() || ref.RunID != SessionRunID(ref.SessionID) || a.Workspace == "" || q.SessionID != ref.SessionID || q.ExecutionID != ref.ExecutionID || q.QueueID == "" || q.Status != QueuedTurnQueued || !q.AcceptsApproval() || !json.Valid(a.Event) {
		return ErrCheckpointConflict
	}
	if old := a.Previous; old != nil {
		if current == nil || current.QueueID != q.QueueID || current.ExecutionID != ref.ExecutionID || current.SessionID != ref.SessionID || current.QueueID != old.QueueID || current.Status != old.Status || !bytes.Equal(current.Request, old.Request) || !current.AcceptsApproval() {
			return ErrCheckpointConflict
		}
	} else if current != nil || a.Grant != nil {
		return ErrCheckpointConflict
	}
	var cp struct {
		Completed       bool
		Wait, WaitOwner string
		Steps           int
	}
	if json.Unmarshal(payload, &cp) != nil || cp.Completed || cp.Wait != a.Wait {
		return ErrCheckpointConflict
	}
	if r := a.Reply; r != nil {
		if r.SessionID != "" && r.SessionID != ref.SessionID || cp.Wait == "" || cp.WaitOwner == "" || r.RunID != ref.RunID || r.InvocationID != cp.WaitOwner || r.CallID != fmt.Sprintf("%s:%d", cp.WaitOwner, cp.Steps) || len(r.Payload) == 0 {
			return ErrCheckpointConflict
		}
	} else if a.Grant != nil {
		return ErrCheckpointConflict
	}
	return nil
}
