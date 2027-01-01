package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// SessionView is a read-only presentation of a single store revision. Session
// carries metadata and the committed history. Entries also include any valid
// in-progress checkpoint. Draft is transient and never part of model input.
type SessionView struct {
	Session Session
	State   RuntimeState
	// LastResult identifies the latest terminal receipt. Use GetTurnResult
	// for the response body. It does not change the current task status.
	LastResult *TurnResult
	lastOrigin storage.Origin
	// AnalysisResult is populated only by AnalysisView for the original linked turn.
	AnalysisResult *TurnResult
	Pending        []PendingRequest
	Entries        []TimelineEntry
	TimelineStart  *int
	Revision       string
	Cursor         int64
	Draft          *AnswerDraft
}

// TimelineEntry preserves the original provider-neutral item and its host
// identity. CallEntryID ties a tool result to a call even when a later turn
// reuses the provider's call ID.
type TimelineEntry struct {
	Outcome      model.ToolOutcome `json:"outcome,omitzero"`
	ID           string            `json:"id"`
	ExecutionID  string            `json:"executionId,omitempty"`
	InputID      string            `json:"inputId,omitempty"`
	StreamID     string            `json:"streamId,omitempty"`
	InvocationID string            `json:"invocationId,omitempty"`
	CallEntryID  string            `json:"callEntryId,omitempty"`
	Narration    bool              `json:"narration,omitempty"`
	Item         json.RawMessage   `json:"item"`
}

// CompletedSourceID identifies the latest completed turn only while it
// still owns the retained timeline tail. Receipts alone survive rewinds.
func (v SessionView) CompletedSourceID() string {
	if v.State.Task.Status != TaskIdle || len(v.State.Queue) > 0 || v.LastResult == nil || v.LastResult.Status != TaskCompleted || v.lastOrigin.Count <= 0 || v.LastResult.ExecutionID != v.lastOrigin.ExecutionID {
		return ""
	}
	return v.LastResult.ExecutionID
}

// View takes no ownership of work and never schedules recovery.
func (r *SessionRuntime) View(ctx context.Context) (SessionView, error) {
	return r.ViewSince(ctx, "")
}

// ViewSince returns current session state, omitting Entries if the caller's
// complete timeline is still current. Compare Revision even for an empty view.
// A changed timeline is returned in full.
func (r *SessionRuntime) ViewSince(ctx context.Context, revision string) (SessionView, error) {
	if r == nil || r.core == nil || ctx == nil {
		return SessionView{}, errors.New("session runtime and context are required")
	}
	return r.core.readSession(ctx, r.sessionID, true, storage.ViewQuery{Since: revision})
}

// TimelineSince reads a presentation delta. Session contains metadata only.
// A store without an indexed transcript returns a complete view instead.
func (r *SessionRuntime) TimelineSince(ctx context.Context, revision string, offset int) (SessionView, error) {
	if r == nil || r.core == nil || ctx == nil || offset < 0 {
		return SessionView{}, errors.New("invalid timeline query")
	}
	return r.core.readSession(ctx, r.sessionID, true, storage.ViewQuery{Delta: true, Since: revision, Offset: offset})
}

func (c *Core) readSession(ctx context.Context, id string, timeline bool, query storage.ViewQuery) (SessionView, error) {
	var v SessionView
	run := c.checkpoints.CheckpointID(id)
	knownRevision := query.Since
	query.MetadataOnly = !timeline
	data, err := c.sessions.ReadView(ctx, id, c.workspace, run, query)
	if err != nil {
		return v, err
	}
	var cp agentloop.Checkpoint
	var summary checkpointSummary
	if data.CheckpointHeader != nil {
		summary, err = lune.DecodeCheckpoint[checkpointState](run, storage.Checkpoint(*data.CheckpointHeader))
		if err != nil {
			return v, err
		}
	} else if data.Checkpoint != nil {
		cp, err = lune.DecodeCheckpoint[agentloop.State](run, *data.Checkpoint)
		if err != nil {
			return v, err
		}
		summary.State.State = cp.State
		summary.Wait, summary.WaitOwner, summary.Steps = cp.Wait, cp.WaitOwner, cp.Steps
		summary.Revision, summary.Completed = cp.Revision, cp.Completed
	}
	current, _ := c.runningTask(id)
	task := projectTask(id, data.Queue, current, taskCheckpoint{summary.State.ExecutionID, summary.Completed})
	if task.Status != TaskRunning && task.ExecutionID != "" && task.ExecutionID == summary.State.ExecutionID && !summary.Completed {
		frozen := summary.State.State
		task.Execution = ExecutionOptions(frozen.Execution)
		task.ModelProfile, task.Provider, task.Model = frozen.ModelProfile, frozen.Provider, frozen.Model
		task.ReasoningEffort, task.ModelOverride = frozen.ReasoningEffort, frozen.ModelOverride
		task.ContextWindow, task.MaxOutputTokens, task.ReserveOutputTokens = frozen.ContextWindow, frozen.MaxOutputTokens, frozen.ReserveOutputTokens
		task.AutoCompact, task.AutoCompactThreshold = frozen.AutoCompact, frozen.AutoCompactThreshold
	}
	if data.Result != nil {
		result, err := decodeTurnResult(*data.Result)
		if err != nil {
			return v, err
		}
		v.AnalysisResult = &result
	}
	v.State = projectQueue(task, data.Queue, summary.State.ExecutionID)
	if data.Timeline != nil {
		v.lastOrigin = data.Timeline.LastOrigin
	}
	v.Cursor = data.Cursor
	if data.LastExecutionID != "" {
		v.LastResult = &TurnResult{ExecutionID: data.LastExecutionID, Status: TaskStatus(data.LastStatus)}
	}
	v.Pending, err = c.projectPending(ctx, id, summary, data.Invocations, task.Status == TaskRunning)
	if !task.Retrying {
		for i := range v.Pending {
			if rec := v.Pending[i].ModelRecovery; rec != nil {
				rec.Failure.Automatic = false
			}
		}
	}
	if err != nil || !timeline {
		return v, err
	}
	saved, err := c.decodeSession(ctx, data.Session)
	if err != nil {
		return v, err
	}
	v.Session = publicSession(saved)
	if hub := c.existingEventHub(id); hub != nil && task.Status == TaskRunning {
		v.Draft = hub.answer(task)
	}
	if d := data.Timeline; d != nil {
		o := d.LastOrigin
		if v.Draft != nil && v.Draft.ID == streamIdentity(o.ExecutionID, o.RequestID, o.Attempt) {
			v.Draft = nil
		}
		v.TimelineStart = &d.Start
		v.Revision = d.Revision
		v.Entries, err = projectItems(id, d.Items, d.Origins, d.Start)
		if err != nil {
			return v, err
		}
		v.reconcileDraft(v.Entries)
		return v, nil
	}
	raw, origins := saved.History, saved.Origins
	if n := len(origins); n > 0 {
		v.lastOrigin = origins[n-1]
	}
	if data.Checkpoint != nil && !cp.Completed && cp.State.ExecutionID == task.ExecutionID && (cp.State.Transcript.Items != nil || cp.State.Transcript.Text != nil) {
		raw, err = json.Marshal(cp.State.Transcript)
		if err != nil {
			return v, err
		}
		origins = cp.State.Origins
	}
	v.Revision, err = timelineRevision(id, raw, origins)
	if err != nil {
		return v, err
	}
	// A committed answer takes precedence over a live draft. Even on a
	// matching revision, check for overlap when the hub still has an answer.
	if v.Revision == knownRevision && v.Draft == nil {
		return v, nil
	}
	entries, err := projectTimeline(id, raw, origins)
	if err != nil {
		return v, err
	}
	v.reconcileDraft(entries)
	if v.Revision != knownRevision {
		v.Entries = entries
	}
	return v, nil
}

func (v *SessionView) reconcileDraft(entries []TimelineEntry) {
	if v.Draft != nil {
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].StreamID == v.Draft.ID {
				v.Draft = nil
				break
			}
		}
	}
}

func streamIdentity(execution, request string, attempt int) string {
	if execution == "" || request == "" {
		return ""
	}
	return fmt.Sprintf("%s:reply:%s:%d", execution, request, max(1, attempt))
}

// Timeline projects committed history without opening a runtime.
func (s Session) Timeline() ([]TimelineEntry, error) {
	return projectTimeline(s.ID, s.History, s.Origins)
}

func timelineRevision(session string, raw json.RawMessage, origins []storage.Origin) (string, error) {
	hash := sha256.New()
	hash.Write([]byte(session))
	hash.Write(raw)
	if err := json.NewEncoder(hash).Encode(origins); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func projectTimeline(session string, raw json.RawMessage, origins []storage.Origin) ([]TimelineEntry, error) {
	var items []json.RawMessage
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &items); err != nil {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return nil, fmt.Errorf("decode timeline: %w", err)
			}
			item, _ := json.Marshal(map[string]string{"role": "user", "type": "message", "content": text})
			items = []json.RawMessage{item}
		}
	}
	return projectItems(session, items, origins, 0)
}
func projectItems(session string, items []json.RawMessage, origins []storage.Origin, offset int) ([]TimelineEntry, error) {
	entries := make([]TimelineEntry, 0, len(items))
	type callKey struct{ execution, id string }
	calls := make(map[callKey]int)
	var speakers []int
	for i, item := range items {
		var info struct {
			Type, Role string
			CallID     string `json:"call_id"`
		}
		if err := json.Unmarshal(item, &info); err != nil {
			return nil, err
		}
		for len(origins) > 0 && origins[0].Start+origins[0].Count <= i+offset {
			origins = origins[1:]
		}
		var o storage.Origin
		if len(origins) > 0 && origins[0].Start <= i+offset {
			o = origins[0]
		}
		entry := TimelineEntry{Item: item, ExecutionID: o.ExecutionID, InputID: o.InputID, InvocationID: o.InvocationID}
		ordinal := i + offset - o.Start
		switch {
		case o.InputID != "":
			entry.ID = fmt.Sprintf("%s:input:%d", o.InputID, ordinal)
		case o.InvocationID != "":
			entry.ID = fmt.Sprintf("%s:result:%d", o.InvocationID, ordinal)
		case o.RequestID != "":
			entry.StreamID = streamIdentity(o.ExecutionID, o.RequestID, o.Attempt)
			entry.ID = entry.StreamID
			if ordinal != 0 || info.Type != "message" {
				entry.ID = fmt.Sprintf("%s:%d", entry.StreamID, ordinal)
			}
		default:
			// Imported history has no originating request. Keep its identity scoped
			// to the session and occurrence without inventing execution ownership.
			entry.ID = fmt.Sprintf("%s:history:%d:%x", session, i+offset, sha256.Sum256(item))
		}
		switch info.Type {
		case "message":
			if info.Role == "user" {
				speakers = nil
				clear(calls)
			}
			if info.Role == "assistant" && o.InvocationID == "" {
				speakers = append(speakers, i)
			}
		case "function_call", "custom_tool_call":
			for _, j := range speakers {
				if entries[j].ExecutionID == o.ExecutionID {
					entries[j].Narration = true
				}
			}
			speakers = nil
			calls[callKey{o.ExecutionID, info.CallID}] = i
		case "function_call_output", "custom_tool_call_output":
			entry.Outcome = o.Outcome
			if j, ok := calls[callKey{o.ExecutionID, info.CallID}]; ok {
				entry.CallEntryID = entries[j].ID
				entries[j].InvocationID = o.InvocationID
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// ControlView reads task, queue, pending decisions and receipt identity
// together, without materializing the transcript or acquiring execution.
func (r *SessionRuntime) ControlView(ctx context.Context) (SessionView, error) {
	if r == nil || r.core == nil || ctx == nil {
		return SessionView{}, errors.New("session runtime and context are required")
	}
	return r.core.readSession(ctx, r.sessionID, false, storage.ViewQuery{})
}

// CommittedView returns only history and public metadata from one Store
// snapshot. It never opens a runtime, claims a lease or consumes a reply.
func (c *Core) CommittedView(ctx context.Context, id string) (SessionView, error) {
	saved, err := c.getSession(ctx, id)
	if err != nil {
		return SessionView{}, err
	}
	if err = c.verifySessionWorkspaceIdentity(saved); err != nil {
		return SessionView{}, err
	}
	entries, err := saved.Timeline()
	if err != nil {
		return SessionView{}, err
	}
	revision, err := timelineRevision(id, saved.History, saved.Origins)
	if err != nil {
		return SessionView{}, err
	}
	return SessionView{Session: publicSession(saved), Entries: entries, Revision: revision}, nil
}

// AnalysisView includes the receipt of the linked execution, even if a
// later turn has completed. Never substitute the session's latest result.
func (c *Core) AnalysisView(ctx context.Context, id string) (SessionView, error) {
	header, err := c.sessionHeader(ctx, id)
	if err != nil {
		return SessionView{}, err
	}
	var query storage.ViewQuery
	if header.Analysis != nil {
		query.ResultExecutionID = header.Analysis.ExecutionID
	}
	v, err := c.readSession(ctx, id, true, query)
	if err != nil {
		return SessionView{}, err
	}
	if v.Session.Analysis != nil && v.Session.Analysis.ExecutionID != query.ResultExecutionID {
		return SessionView{}, storage.ErrCheckpointConflict
	}
	return v, nil
}
