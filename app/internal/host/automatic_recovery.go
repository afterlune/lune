package core

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"time"

	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// RecoveryMode resolves the policy for a newly admitted turn.
func (c *Core) RecoveryMode(settings SessionSettings) string {
	if c == nil || !c.durableRecovery {
		return "off"
	}
	if settings.Recovery != "" {
		return settings.Recovery
	}
	if mode := c.ProjectRuntimeConfig().Recovery; mode != "" {
		return mode
	}
	return "auto"
}

// RecoverySource identifies the setting that selected the effective policy.
func (c *Core) RecoverySource(settings SessionSettings) string {
	if c == nil || !c.durableRecovery {
		return "host"
	}
	if settings.Recovery != "" {
		return "session"
	}
	cfg := c.ProjectRuntimeConfig()
	if cfg.RecoverySource != "" {
		return cfg.RecoverySource
	}
	if cfg.Recovery != "" {
		return "config.json"
	}
	return "default"
}

func (c *Core) cancelRecoveryTimer(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelRecoveryTimerLocked(id)
}

func (c *Core) cancelRecoveryTimerLocked(id string) {
	if timer := c.retries[id]; timer != nil {
		timer.Stop()
		delete(c.retries, id)
	}
}

func retryPending(q storage.QueuedTurn) bool {
	if q.Status != storage.QueuedTurnPaused {
		return false
	}
	var marker struct {
		RetryAt time.Time `json:"retry_at"`
	}
	return json.Unmarshal(q.Request, &marker) == nil && !marker.RetryAt.IsZero()
}

type retryAlarm struct {
	*time.Timer
	binding   string
	scheduled time.Time
	earlier   time.Time
}

// A successful request on the same binding is stronger evidence than an
// interface change. Never probe an unrelated destination or lift Retry-After.
func (c *Core) modelReachable(binding string) {
	if binding == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, alarm := range c.retries {
		if alarm.binding != binding || !alarm.earlier.IsZero() || time.Until(alarm.scheduled) < time.Second {
			continue
		}
		delay := time.Duration(rand.Int64N(int64(time.Second)))
		if alarm.Stop() {
			alarm.earlier = time.Now().Add(delay)
			alarm.Reset(delay)
		}
	}
}

func (c *Core) retryDue(id string, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	if !time.Now().Before(at) {
		return true
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	alarm := c.retries[id]
	return alarm != nil && alarm.scheduled.Equal(at) && !alarm.earlier.IsZero() && !time.Now().Before(alarm.earlier)
}

// A timer only asks the ordinary queue owner to look again. Admission still
// requires a matching checkpoint, queued request, workspace and authority.
func (c *Core) scheduleRecovery(q storage.QueuedTurn) {
	if !c.durableRecovery || q.Status != storage.QueuedTurnPaused {
		return
	}
	req, err := decodeStoredTurnRequest(q.Request)
	if err != nil || req.RetryAt.IsZero() {
		return
	}
	id := q.SessionID
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return
	}
	if c.retries == nil {
		c.retries = make(map[string]*retryAlarm)
	}
	if old := c.retries[id]; old != nil {
		if old.scheduled.Equal(req.RetryAt) && !old.earlier.IsZero() && time.Now().Before(old.earlier) {
			return
		}
		old.Stop()
	}
	timer := &retryAlarm{scheduled: req.RetryAt, binding: req.NetworkBinding}
	timer.Timer = time.AfterFunc(time.Until(req.RetryAt), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.retries[id] != timer {
			return
		}
		c.startQueueDrainLocked(id)
	})
	c.retries[id] = timer
}

// PauseRecovery stops scheduled retries without discarding the pending model request.
func (r *SessionRuntime) PauseRecovery(ctx context.Context, executionID string) error {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return storage.ErrCheckpointConflict
	}
	return r.core.pauseRecovery(ctx, r.sessionID, executionID)
}
func (c *Core) pauseRecovery(ctx context.Context, id, exec string) error {
	leave, err := c.queue.inboxes.enter(ctx, id)
	if err != nil {
		return err
	}
	defer leave()
	q, ok, err := c.queue.store.QueuedTurnByExecutionID(ctx, id, exec)
	if err != nil {
		return err
	}
	if !ok || !retryPending(q) {
		return storage.ErrCheckpointConflict
	}
	cp, err := c.checkpoints.summaryFor(ctx, id)
	if err != nil {
		return err
	}
	recovery, ok := checkpointModelRecovery(cp)
	if !ok || recovery.ExecutionID != exec {
		return storage.ErrCheckpointConflict
	}
	req, err := decodeStoredTurnRequest(q.Request)
	if err != nil {
		return err
	}
	req.RetryAt = time.Time{}
	req.NetworkBinding = ""
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	f := recovery.Failure
	f.Automatic = false
	encoded, err := encodeModelFailure(&f)
	if err != nil {
		return err
	}
	event := mustMarshalEvent(Event{Kind: EventModelRecoveryRequired, SessionID: id, ExecutionID: exec, Status: TaskPaused, ModelFailure: &f})
	if err = c.queue.store.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: id, ExecutionID: exec, QueueID: q.QueueID, Previous: &q, Request: raw, ModelFailure: encoded, Events: []json.RawMessage{event}}); err != nil {
		return err
	}
	c.cancelRecoveryTimer(id)
	c.notifyEventHub(id)
	return nil
}

// RestorePendingWork reattaches the workspace's durable queue after the host
// has installed permissions and resources. Manual pauses stay dormant.
func (c *Core) RestorePendingWork(ctx context.Context) error {
	rows, err := c.ListSessionTaskSnapshots(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, row := range rows {
		if row.Status != TaskQueued && !row.Retrying {
			continue
		}
		h, err := c.OpenSessionRuntime(ctx, row.SessionID)
		if errors.Is(err, ErrSessionInUse) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if err = h.Close(context.Background()); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// RetryModel addresses precisely the decision shown by a client. A mode
// change is bound to this resume, never copied from mutable defaults.
func (r *SessionRuntime) RetryModel(ctx context.Context, exec, call, mode string, limit PermissionMode) (TurnSubmission, error) {
	if r == nil || r.core == nil || ctx == nil || exec == "" || call == "" || limit == "" || !projectconfig.ValidRecovery(mode) {
		return TurnSubmission{}, storage.ErrCheckpointConflict
	}
	cp, err := r.core.checkpoints.summaryFor(ctx, r.sessionID)
	if err != nil {
		return TurnSubmission{}, err
	}
	rec, ok := checkpointModelRecovery(cp)
	if !ok || rec.ExecutionID != exec || rec.CallID != call {
		return TurnSubmission{}, storage.ErrCheckpointConflict
	}
	sub, _, err := r.core.recoverSession(ctx, r.sessionID, recoveryOptions{observed: &cp, limit: limit, mode: mode})
	return sub, err
}
