package core

import (
	"context"
	"sort"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// taskTracker owns process-local task and attempt state. Callers hold Core.mu
// for transitions, or its read lock for observations.
type taskTracker struct {
	bySession  map[string]TaskState
	latest     string
	steering   map[string]string
	executions map[string]*turnExecution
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

func (t *taskTracker) execution(id string) *turnExecution {
	if t.executions == nil {
		t.executions = make(map[string]*turnExecution)
	}
	if t.executions[id] == nil {
		t.executions[id] = &turnExecution{}
	}
	return t.executions[id]
}

func (t *taskTracker) runDone(id string) <-chan struct{} {
	if x := t.executions[id]; x != nil {
		return x.done
	}
	return nil
}

func (t *taskTracker) clearInterrupt(id string) {
	if x := t.executions[id]; x != nil && !x.finishing {
		x.interrupted = false
		if x.done == nil && x.waiter == nil && x.cancel == nil {
			delete(t.executions, id)
		}
	}
}

func (t *taskTracker) anyRunning() bool {
	for _, state := range t.bySession {
		if state.Status == TaskRunning {
			return true
		}
	}
	return false
}

func (t *taskTracker) running(sessionID string) bool {
	return t.bySession[sessionID].Status == TaskRunning
}

func (t *taskTracker) record(state TaskState) {
	if t.bySession == nil {
		t.bySession = make(map[string]TaskState)
	}
	t.bySession[state.SessionID] = state
	t.latest = state.SessionID
}

func (t *taskTracker) recordQueued(q storage.QueuedTurn, status TaskStatus) {
	state := t.bySession[q.SessionID]
	if state.ExecutionID != q.ExecutionID {
		state = TaskState{SessionID: q.SessionID, ExecutionID: q.ExecutionID}
	}
	state.Status, state.QueueID = status, q.QueueID
	t.record(state)
}

func (t *taskTracker) releaseChild(link delegation) {
	state, ok := t.bySession[link.SessionID]
	if !ok || state.ExecutionID != link.ExecutionID || state.Status == TaskRunning {
		return
	}
	delete(t.bySession, link.SessionID)
	if t.latest == link.SessionID {
		t.latest = link.ParentSessionID
	}
}

func (t *taskTracker) state(id string) (TaskState, bool) {
	state, ok := t.bySession[id]
	return state, ok
}

func (t *taskTracker) last() TaskState {
	if state, ok := t.bySession[t.latest]; ok {
		return state
	}
	return TaskState{Status: TaskIdle}
}

func (t *taskTracker) active() []TaskState {
	ids := make([]string, 0, len(t.bySession))
	for id, state := range t.bySession {
		if state.Status == TaskRunning {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	states := make([]TaskState, 0, len(ids))
	for _, id := range ids {
		states = append(states, t.bySession[id])
	}
	return states
}

func (t *taskTracker) start(state TaskState, cancel context.CancelFunc) {
	t.record(state)
	if t.steering == nil {
		t.steering = make(map[string]string)
	}
	t.steering[state.SessionID] = state.ExecutionID
	if cancel != nil {
		t.execution(state.ExecutionID).cancel = cancel
	}
}

func (t *taskTracker) end(sessionID, taskID string) {
	state, ok := t.bySession[sessionID]
	if ok && state.TaskID == taskID {
		if x := t.executions[state.ExecutionID]; x != nil {
			x.cancel = nil
			if x.done == nil && x.waiter == nil {
				delete(t.executions, state.ExecutionID)
			}
		}
		if t.steering[sessionID] == state.ExecutionID {
			delete(t.steering, sessionID)
		}

		if state.Status == TaskRunning && state.QueueID == "" {
			state.Status = TaskIdle
			t.record(state)
		}
	}
}

func (t *taskTracker) cancelAll() {
	for _, x := range t.executions {
		if x.cancel != nil {
			x.cancel()
		}
	}
}

func (t *taskTracker) takeAllWaiters() []chan error {
	var waiters []chan error
	for id := range t.executions {
		if w := t.takeWaiter(id); w != nil {
			waiters = append(waiters, w)
		}
	}
	return waiters
}

func (t *taskTracker) takeWaiter(id string) chan error {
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

func (t *taskTracker) registerWaiter(id string, w chan error) { t.execution(id).waiter = w }
func (t *taskTracker) beginAttempt(id string) chan error {
	x := t.execution(id)
	x.done = make(chan struct{})
	w := x.waiter
	x.waiter = nil
	return w
}

func (t *taskTracker) releaseAttempt(id string) {
	x := t.executions[id]
	if x.waiter == nil {
		delete(t.executions, id)
	} else {
		// A recovery may already have queued a new waiter for this execution.
		t.executions[id] = &turnExecution{waiter: x.waiter}
	}
	close(x.done)
}

func (t *taskTracker) steeringParent(sessionID string) (string, bool) {
	id, ok := t.steering[sessionID]
	return id, ok
}

func (t *taskTracker) stopSteering(sessionID string) { delete(t.steering, sessionID) }
func (t *taskTracker) finishing(id string) bool {
	x := t.executions[id]
	return x != nil && x.finishing
}

func (t *taskTracker) interrupted(id string) bool {
	x := t.executions[id]
	return x != nil && x.interrupted
}

func (t *taskTracker) beginFinish(id string) bool {
	x := t.execution(id)
	x.finishing = true
	return x.interrupted
}

func (t *taskTracker) requestInterrupt(id string) { t.execution(id).interrupted = true }

// interruptRunning marks only the attempt currently owned by this session.
// Invoke the cancellation function after releasing the host lock.
func (t *taskTracker) interruptRunning(sessionID, id string) (context.CancelFunc, bool) {
	state, ok := t.state(sessionID)
	if !ok || state.Status != TaskRunning || state.ExecutionID != id {
		return nil, false
	}
	x := t.executions[id]
	if x == nil || x.cancel == nil || x.finishing {
		return nil, true
	}
	x.interrupted = true
	return x.cancel, true
}

func (t *taskTracker) discard(sessionID string) {
	if state, ok := t.bySession[sessionID]; ok && state.Status == TaskPaused {
		t.bySession[sessionID] = TaskState{SessionID: sessionID, Status: TaskIdle}
	}
}
