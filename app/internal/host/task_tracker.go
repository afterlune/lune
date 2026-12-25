package core

import (
	"context"
	"sort"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// sessionRegistry holds one owner per session, shared by all runtime handles.
// Core.mu protects only short in-memory transitions and observations.
type sessionRegistry struct {
	byID   map[string]*sessionOwner
	latest string
	leases inboxes
}

type sessionOwner struct {
	hub        *sessionEventHub
	lease      *sessionLockEntry
	draining   bool
	task       TaskState
	steering   string
	approvals  map[string]pendingApproval
	executions map[string]*turnExecution
}

func (t *sessionRegistry) ensure(id string) *sessionOwner {
	if t.byID == nil {
		t.byID = make(map[string]*sessionOwner)
	}
	if t.byID[id] == nil {
		t.byID[id] = &sessionOwner{}
	}
	return t.byID[id]
}
func (t *sessionRegistry) lease(id string) *sessionLockEntry {
	if o := t.byID[id]; o != nil {
		return o.lease
	}
	return nil
}
func (t *sessionRegistry) isDraining(id string) bool { return t.byID[id] != nil && t.byID[id].draining }
func (t *sessionRegistry) idle() bool {
	for _, o := range t.byID {
		if o.draining {
			return false
		}
	}
	return true
}
func (t *sessionRegistry) cancelAll() {
	for _, o := range t.byID {
		o.cancelAll()
	}
}
func (t *sessionRegistry) takeAllWaiters() (w []chan error) {
	for _, o := range t.byID {
		w = append(w, o.takeAllWaiters()...)
	}
	return w
}

// turnExecution owns the in-process state of a queued or running attempt.
// All access is serialized by Core.mu. Recovery reuses the durable execution
// ID but must never inherit a prior attempt's interrupt or completion signal.
type turnExecution struct {
	cancel                 context.CancelFunc
	done                   chan struct{}
	waiter                 chan error
	interrupted, finishing bool
}

func (t *sessionOwner) execution(id string) *turnExecution {
	if t.executions == nil {
		t.executions = make(map[string]*turnExecution)
	}
	if t.executions[id] == nil {
		t.executions[id] = &turnExecution{}
	}
	return t.executions[id]
}

func (t *sessionOwner) runDone(id string) <-chan struct{} {
	if t == nil {
		return nil
	}
	if x := t.executions[id]; x != nil {
		return x.done
	}
	return nil
}

func (t *sessionRegistry) anyRunning() bool {
	for _, state := range t.byID {
		if state.task.Status == TaskRunning {
			return true
		}
	}
	return false
}

func (t *sessionRegistry) running(sessionID string) bool {
	return t.byID[sessionID] != nil && t.byID[sessionID].task.Status == TaskRunning
}

func (t *sessionRegistry) record(state TaskState) {
	t.ensure(state.SessionID).task = state
	t.latest = state.SessionID
}

func (t *sessionRegistry) recordQueued(q storage.QueuedTurn, status TaskStatus) {
	state, _ := t.state(q.SessionID)
	if state.ExecutionID != q.ExecutionID {
		state = TaskState{SessionID: q.SessionID, ExecutionID: q.ExecutionID}
	}
	state.Status, state.QueueID = status, q.QueueID
	t.record(state)
}

func (t *sessionRegistry) releaseChild(link delegation) {
	state, ok := t.state(link.SessionID)
	if !ok || state.ExecutionID != link.ExecutionID || state.Status == TaskRunning {
		return
	}
	t.byID[link.SessionID].task = TaskState{}
	if t.latest == link.SessionID {
		t.latest = link.ParentSessionID
	}
}

func (t *sessionRegistry) state(id string) (TaskState, bool) {
	if o := t.byID[id]; o != nil {
		return o.task, o.task.SessionID != ""
	}
	return TaskState{}, false
}

func (t *sessionRegistry) last() TaskState {
	if state, ok := t.state(t.latest); ok {
		return state
	}
	return TaskState{Status: TaskIdle}
}

func (t *sessionRegistry) active() []TaskState {
	ids := make([]string, 0, len(t.byID))
	for id, state := range t.byID {
		if state.task.Status == TaskRunning {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	states := make([]TaskState, 0, len(ids))
	for _, id := range ids {
		states = append(states, t.byID[id].task)
	}
	return states
}

func (t *sessionRegistry) start(state TaskState, cancel context.CancelFunc) {
	t.record(state)
	o := t.byID[state.SessionID]
	o.steering = state.ExecutionID
	if cancel != nil {
		o.execution(state.ExecutionID).cancel = cancel
	}
}

func (t *sessionRegistry) end(sessionID, taskID string) {
	state, ok := t.state(sessionID)
	if ok && state.TaskID == taskID {
		if x := t.byID[sessionID].executions[state.ExecutionID]; x != nil {
			x.cancel = nil
			if x.done == nil && x.waiter == nil {
				delete(t.byID[sessionID].executions, state.ExecutionID)
			}
		}
		if t.byID[sessionID].steering == state.ExecutionID {
			t.byID[sessionID].steering = ""
		}

		if state.Status == TaskRunning && state.QueueID == "" {
			state.Status = TaskIdle
			t.record(state)
		}
	}
}

func (t *sessionOwner) cancelAll() {
	for _, x := range t.executions {
		if x.cancel != nil {
			x.cancel()
		}
	}
}

func (t *sessionOwner) takeAllWaiters() []chan error {
	var waiters []chan error
	for id := range t.executions {
		if w := t.takeWaiter(id); w != nil {
			waiters = append(waiters, w)
		}
	}
	return waiters
}

func (t *sessionOwner) takeWaiter(id string) chan error {
	if t == nil {
		return nil
	}

	x := t.executions[id]
	if x == nil {
		return nil
	}
	w := x.waiter
	x.waiter = nil
	if x.done == nil && x.cancel == nil {
		delete(t.executions, id)
	}
	return w
}

func (t *sessionOwner) registerWaiter(id string, w chan error) { t.execution(id).waiter = w }
func (t *sessionOwner) beginAttempt(id string) chan error {
	x := t.execution(id)
	x.done = make(chan struct{})
	w := x.waiter
	x.waiter = nil
	return w
}

func (t *sessionOwner) releaseAttempt(id string) {
	x := t.executions[id]
	if x.waiter == nil {
		delete(t.executions, id)
	} else {
		// A recovery may already have queued a new waiter for this execution.
		t.executions[id] = &turnExecution{waiter: x.waiter}
	}
	close(x.done)
}

func (t *sessionRegistry) steeringParent(sessionID string) (string, bool) {
	if o := t.byID[sessionID]; o != nil {
		return o.steering, o.steering != ""
	}
	return "", false
}

func (t *sessionRegistry) stopSteering(sessionID string) { t.byID[sessionID].steering = "" }
func (t *sessionOwner) finishing(id string) bool {
	if t == nil {
		return false
	}

	x := t.executions[id]
	return x != nil && x.finishing
}

func (t *sessionOwner) interrupted(id string) bool {
	if t == nil {
		return false
	}

	x := t.executions[id]
	return x != nil && x.interrupted
}

func (t *sessionOwner) beginFinish(id string) bool {
	x := t.execution(id)
	x.finishing = true
	return x.interrupted
}

func (t *sessionOwner) requestInterrupt(id string) { t.execution(id).interrupted = true }

// interruptRunning marks only the attempt currently owned by this session.
// Invoke the cancellation function after releasing the host lock.
func (t *sessionRegistry) interruptRunning(sessionID, id string) (context.CancelFunc, bool) {
	state, ok := t.state(sessionID)
	if !ok || state.Status != TaskRunning || state.ExecutionID != id {
		return nil, false
	}
	x := t.byID[sessionID].executions[id]
	// Between run returning and beginFinish, cancellation can still win
	// even though there is no longer a context to cancel.
	if x == nil || x.finishing || x.cancel == nil && x.done == nil {
		return nil, false
	}
	x.interrupted = true
	return x.cancel, true
}

func (t *sessionRegistry) discard(sessionID string) {
	if state, ok := t.state(sessionID); ok && state.Status == TaskPaused {
		t.byID[sessionID].task = TaskState{SessionID: sessionID, Status: TaskIdle}
	}
}

func (t *sessionRegistry) pending(id string) map[string]pendingApproval {
	if o := t.byID[id]; o != nil {
		return o.approvals
	}
	return nil
}
