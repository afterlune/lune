package lune

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"unicode/utf8"
)

var (
	ErrBusy    = errors.New("session already has an active execution")
	ErrClosed  = errors.New("session closed")
	ErrPending = errors.New("resume the pending execution first")
)

func newID() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

// Session serializes turns for one conversation. The Store is authoritative.
// Different sessions may use the same model, limiter and backing store.
type Session[S State] struct {
	mu          sync.Mutex
	id          string
	loop        Loop[S]
	active      *Execution[S]
	closed      bool
	subscribers map[uint64]func(Event)
	next        uint64
}

// Event reports a committed boundary or a transient model delta.
type Event struct {
	SessionID, ExecutionID string
	Kind                   string
	Step                   int
	Delta                  string
}

// Execution is the handle for one attempt. Only Interrupt cancels the work.
// Cancelling the context passed to Wait only stops that waiter.
type Execution[S State] struct {
	session  *Session[S]
	id       string
	cancel   context.CancelFunc
	done     chan struct{}
	result   Result[S]
	err      error
	revision uint64
}

func (e *Execution[S]) ID() string            { return e.id }
func (e *Execution[S]) Done() <-chan struct{} { return e.done }
func (e *Execution[S]) Interrupt()            { e.cancel() }
func (e *Execution[S]) Wait(ctx context.Context) (Result[S], error) {
	select {
	case <-e.done:
		return e.result, e.err
	default:
	}
	select {
	case <-e.done:
		return e.result, e.err
	case <-ctx.Done():
		return Result[S]{}, ctx.Err()
	}
}

func (s *Session[S]) ID() string { return s.id }
func (s *Session[S]) Subscribe(fn func(Event)) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil || s.closed {
		return func() {}
	}
	if s.subscribers == nil {
		s.subscribers = make(map[uint64]func(Event))
	}
	s.next++
	id := s.next
	s.subscribers[id] = fn
	return func() { s.mu.Lock(); delete(s.subscribers, id); s.mu.Unlock() }
}
func (s *Session[S]) emit(event Event) {
	s.mu.Lock()
	var listeners []func(Event)
	for _, fn := range s.subscribers {
		listeners = append(listeners, fn)
	}
	s.mu.Unlock()
	for _, fn := range listeners {
		func() { var err error; defer CatchPanic("observer", &err); fn(event) }()
	}
}

// Close interrupts outstanding work and waits for admitted calls to finish.
// Observers run synchronously and must not wait for the execution they observe.
func (s *Session[S]) Close() error {
	s.mu.Lock()
	s.closed = true
	e := s.active
	s.subscribers = nil
	s.mu.Unlock()
	if e != nil {
		e.Interrupt()
		<-e.done
	}
	return nil
}

// NewSession creates a conversation using the supplied model, tools and store.
func NewSession(cfg Config) (*Session[Conversation], error) {
	l, err := cfg.configure()
	if err != nil {
		return nil, err
	}
	return l.NewSession()
}

// NewSession binds a host-defined protocol to the same execution driver as
// NewSession. Hosts with prepared state use StartState and Continue.
func (l Loop[S]) NewSession() (*Session[S], error) {
	id := l.ID
	if id == "" {
		id = newID()
	}
	if err := l.validate(); err != nil {
		return nil, err
	}

	return &Session[S]{id: id, loop: l}, nil
}

// Snapshot reads a detached copy of the last committed state.
func (s *Session[S]) Snapshot(ctx context.Context) (Checkpoint[S], error) {
	return s.loop.Checkpoints.Load(ctx, s.id)
}

func (s *Session[S]) Run(ctx context.Context, text string) (Result[S], error) {
	e, err := s.Start(ctx, text)
	if err != nil {
		return Result[S]{}, err
	}
	return e.Wait(context.Background())
}
func (s *Session[S]) Start(ctx context.Context, text string) (*Execution[S], error) {
	return s.StartContent(ctx, TextContent(text))
}

// StartContent submits ordered text and media parts. The session keeps a
// detached copy and the caller may reuse its input after StartContent returns.
func (s *Session[S]) StartContent(ctx context.Context, input Content) (*Execution[S], error) {
	return s.launch(ctx, input, nil, nil)
}
func (s *Session[S]) Resume(ctx context.Context) (*Execution[S], error) { return s.Continue(ctx, nil) }
func (s *Session[S]) Continue(ctx context.Context, reply *ResumeInput) (*Execution[S], error) {
	return s.launch(ctx, nil, &continuation{reply: reply}, nil)
}

type continuation struct {
	execution string
	revision  uint64
	reply     *ResumeInput
}

// ContinueAt resumes only the exact checkpoint inspected by the caller.
// A stale identity or revision fails before restoration or any callbacks.
func (s *Session[S]) ContinueAt(ctx context.Context, executionID string, revision uint64, reply *ResumeInput) (*Execution[S], error) {
	if executionID == "" || revision == 0 {
		return nil, ErrCheckpointConflict
	}
	return s.launch(ctx, nil, &continuation{executionID, revision, reply}, nil)
}

// StartState starts a prepared turn in a host-managed conversation. The
// checkpoint must be absent. Creation uses the same conditional commit as Start.
func (s *Session[S]) StartState(ctx context.Context, state S) (*Execution[S], error) {
	return s.launch(ctx, nil, nil, &state)
}

func (s *Session[S]) launch(ctx context.Context, input Content, next *continuation, initial *S) (*Execution[S], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.active != nil {
		return nil, ErrBusy
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l := s.loop
	var cp Checkpoint[S]
	err := ErrNotFound
	if initial == nil {
		cp, err = s.Snapshot(ctx)
	}
	resume := next != nil
	if err != nil && (resume || !errors.Is(err, ErrNotFound)) {
		return nil, err
	}
	var reply *ResumeInput
	if resume {
		_, execution := cp.State.Identity()
		if next.revision != 0 && (execution != next.execution || cp.Revision != next.revision) {
			return nil, ErrCheckpointConflict
		}
		if cp.Completed {
			return nil, errors.New("task already completed")
		}
		if l.check != nil {
			if err := l.check(cp.State); err != nil {
				return nil, err
			}
		}
		if next.reply != nil {
			r := *next.reply
			r.Payload = append([]byte(nil), r.Payload...)
			reply = &r
		}
	} else {
		var previous *S
		var prevID string
		if err == nil {
			if !cp.Completed {
				return nil, ErrPending
			}
			previous = &cp.State
			_, prevID = cp.State.Identity()
		}
		var state S
		if initial != nil {
			state = *initial
			err = nil
		} else if l.Begin != nil {
			state, err = l.Begin(ctx, s.id, input.Clone(), previous)
		} else {
			return nil, errors.New("session requires prepared state")
		}
		if err != nil {
			return nil, err
		}
		if key, _ := state.Identity(); key != s.id {
			return nil, errors.New("wrong session identity")
		}
		cp = Checkpoint[S]{StepResult: StepResult[S]{State: state}, Revision: cp.Revision, previous: prevID}
		if err = l.Checkpoints.Save(ctx, &cp); err != nil {
			return nil, err
		}
	}
	_, id := cp.State.Identity()
	ctx, cancel := context.WithCancel(ctx)
	ctx = context.WithValue(ctx, deltaKey{}, func(text string) { s.emit(Event{SessionID: s.id, ExecutionID: id, Kind: "delta", Delta: text}) })
	e := &Execution[S]{session: s, id: id, cancel: cancel, done: make(chan struct{}), revision: cp.Revision}
	s.active = e
	l.Checkpoints.save = e.save
	go func() {
		defer func() {
			cancel()
			s.mu.Lock()
			s.active = nil
			close(e.done)
			s.mu.Unlock()
		}()
		defer CatchPanic("execution", &e.err)
		s.emit(Event{SessionID: s.id, ExecutionID: id, Kind: "started"})
		if resume {
			e.result, e.err = l.resume(ctx, cp, reply)
		} else {
			e.result, e.err = l.run(ctx, cp)
		}
		s.emit(Event{SessionID: s.id, ExecutionID: id, Kind: "finished"})
	}()
	return e, nil
}

// Steer schedules input at the next model boundary. FollowUp waits until
// the current answer has been committed. Both persist before returning.
func (e *Execution[S]) Steer(ctx context.Context, text string) error {
	return e.enqueue(ctx, text, false)
}
func (e *Execution[S]) FollowUp(ctx context.Context, text string) error {
	return e.enqueue(ctx, text, true)
}
func (e *Execution[S]) enqueue(ctx context.Context, text string, follow bool) error {
	s := e.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.active != e {
		return ErrClosed
	}
	if s.loop.Input == nil || !utf8.ValidString(text) || strings.TrimSpace(text) == "" {
		return errors.New("unsupported or empty input")
	}
	cp, err := s.Snapshot(ctx)
	if err != nil {
		return err
	}
	if cp.Completed || cp.Revision != e.revision || !cp.matches(s.id, e.id) {
		return ErrCheckpointConflict
	}
	cp.Inputs = append(cp.Inputs, QueuedInput{Text: text, FollowUp: follow})
	if err = s.loop.Checkpoints.Save(ctx, &cp); err != nil {
		return err
	}
	e.revision = cp.Revision
	return nil
}

func (e *Execution[S]) save(ctx context.Context, cp *Checkpoint[S], reply *ResumeInput) error {
	s := e.session
	err := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return e.commitLocked(ctx, cp, reply)
	}()
	if err == nil {
		s.emit(Event{SessionID: s.id, ExecutionID: e.id, Kind: "committed", Step: cp.Steps})
	}
	return err
}

func (e *Execution[S]) commitLocked(ctx context.Context, cp *Checkpoint[S], reply *ResumeInput) error {
	s := e.session
	if cp.Revision != e.revision {
		// Only locally acknowledged inputs may advance the expected revision.
		latest, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if latest.Revision != e.revision || !latest.matches(s.id, e.id) {
			return ErrCheckpointConflict
		}
		cp.Revision = latest.Revision
		cp.Inputs = latest.Inputs
	}
	if len(cp.Inputs) > 0 && !cp.State.HasCalls() && cp.Wait == "" {
		follow := cp.Completed && !hasSteering(cp.Inputs)
		pending := cp.Inputs[:0]
		for _, input := range cp.Inputs {
			if input.FollowUp && !follow {
				pending = append(pending, input)
				continue
			}
			if s.loop.Input == nil {
				return errors.New("no input handler")
			}
			if err := s.loop.Input(&cp.State, input.Text, input.FollowUp); err != nil {
				return err
			}
			cp.Completed = false
			follow = false
		}
		cp.Inputs = pending
	}
	if !cp.matches(s.id, e.id) {
		return ErrCheckpointConflict
	}
	if err := s.loop.Checkpoints.commit(ctx, cp, reply); err != nil {
		return err
	}
	e.revision = cp.Revision
	return nil
}

func (s *Session[S]) Fork(ctx context.Context) (*Session[S], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if s.active != nil {
		return nil, ErrBusy
	}
	cp, err := s.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if !cp.Completed || s.loop.Fork == nil {
		return nil, ErrPending
	}
	id := newID()
	state, err := s.loop.Fork(cp.State, id)
	if err != nil {
		return nil, err
	}
	if key, _ := state.Identity(); key != id {
		return nil, ErrCheckpointConflict
	}
	if err = s.loop.Checkpoints.Create(ctx, Checkpoint[S]{StepResult: StepResult[S]{State: state, Completed: true}}); err != nil {
		return nil, err
	}
	l := s.loop
	l.ID = id
	return l.NewSession()
}

// Resolve records a verified outcome without invoking the tool again.
func (s *Session[S]) Resolve(ctx context.Context, id string, output Content) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.active != nil {
		return ErrBusy
	}
	cp, err := s.Snapshot(ctx)
	if err != nil {
		return err
	}
	if cp.Completed || s.loop.Resolve == nil {
		return errors.New("no pending tool outcome")
	}
	_, execution := cp.State.Identity()
	if err = s.loop.Resolve(&cp.State, id, output); err != nil {
		return err
	}
	if !cp.matches(s.id, execution) {
		return ErrCheckpointConflict
	}
	return s.loop.Checkpoints.Save(ctx, &cp)
}

type deltaKey struct{}

func emitDelta(ctx context.Context, text string) {
	if emit, ok := ctx.Value(deltaKey{}).(func(string)); ok {
		emit(text)
	}
}
