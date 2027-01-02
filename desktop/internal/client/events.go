package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

type Event struct {
	Team                                                            *AgentReport
	AgentTask, AgentRole, Provider, ModelProfile, Model, OccurredAt string
	Extension                                                       *struct{ Extension, Type string }
	Compaction                                                      *struct {
		Stage, Backend, Reason, Error string
		BeforeTokens, AfterTokens     int
	}
	ModelFailure                                                 *Failure
	Kind, ExecutionID, TaskID, Status, AgentID, AgentName, Error string
	Cursor                                                       uint64
	Stream                                                       *struct {
		StreamID, Type, Delta, Purpose, RequestID string
		Sequence                                  int64
		LiveTokensPerSecond                       float64
	}
	Tool *struct {
		ID, InvocationID, Name, AgentID, Outcome string
		Arguments                                json.RawMessage
		Failed, Canceled                         bool
	}
}

func ID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type inbox struct {
	mu     sync.Mutex
	events []Event
	bytes  int
	failed bool
	wake   chan struct{}
}

func (b *inbox) push(e Event, size int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failed {
		return
	}
	b.bytes += size
	if e.Kind == "runtime_stream_failed" || len(b.events) >= 2048 || b.bytes > 8<<20 {
		b.failed = true
		b.events = nil
	} else {
		b.events = append(b.events, e)
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *inbox) take() ([]Event, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	batch := b.events
	b.events = nil
	b.bytes = 0
	return batch, !b.failed
}

func (c *Client) route(raw json.RawMessage) error {
	var n struct {
		SubscriptionID string
		Event          Event
	}
	if json.Unmarshal(raw, &n) != nil || n.Event.Kind == "" || n.SubscriptionID == "" {
		return errors.New("invalid runtime event")
	}
	c.mu.Lock()
	box := c.inboxes[n.SubscriptionID]
	c.mu.Unlock()
	if box != nil {
		box.push(n.Event, len(raw))
	}
	return nil
}

type Update struct {
	View   *View
	Events []Event
	State  string
	Err    error
}

// Subscription has one consumer. The socket reader never blocks on the
// renderer. Refresh requests coalesce while a complete suffix is in flight.
type Subscription struct {
	refresh chan struct{}
}

func (s *Subscription) Refresh() {
	if s != nil {
		select {
		case s.refresh <- struct{}{}:
		default:
		}
	}
}

func (c *Client) Watch(ctx context.Context, session string, base *View, deliver func(Update)) *Subscription {
	sub := &Subscription{refresh: make(chan struct{}, 1)}
	go func() {
		if base != nil && base.Session.ID != session {
			base = nil
		}
		failures := 0
		for ctx.Err() == nil {
			deliver(Update{State: "syncing"})
			err := sub.attach(ctx, c, session, &base, func(u Update) {
				if u.State == "ready" {
					failures = 0
				}
				deliver(u)
			})
			if ctx.Err() != nil {
				return
			}
			var rpc *RPCError
			var reason struct{ Code string }
			if errors.As(err, &rpc) && json.Unmarshal(rpc.Data, &reason) == nil && reason.Code == "session_in_use" {
				view, problem := loadView(ctx, c, session, "", nil, true)
				if problem == nil {
					deliver(Update{State: "occupied", View: view})
					return
				}
				err = problem
			}
			if failures >= 3 || errors.Is(err, ErrDisconnected) {
				deliver(Update{State: "lost", Err: err})
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-c.Done():
				deliver(Update{State: "lost", Err: ErrDisconnected})
				return
			case <-time.After((250 * time.Millisecond) << failures):
				failures++
			}
		}
	}()
	return sub
}

func (s *Subscription) attach(ctx context.Context, c *Client, session string, base **View, deliver func(Update)) error {
	id := ID()
	box := &inbox{wake: make(chan struct{}, 1)}
	c.mu.Lock()
	c.inboxes[id] = box
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.inboxes, id)
		c.mu.Unlock()
		go func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = c.Call(cleanup, "runtime.unsubscribe", Params{"subscriptionId": id}, nil)
		}()
	}()
	params := Params{"subscriptionId": id, "sessionId": session}
	var cursor uint64
	if *base == nil {
		params["fromNow"] = true
	} else {
		cursor = (*base).Cursor
		params["afterCursor"] = cursor
	}
	if err := c.Call(ctx, "runtime.subscribe", params, nil); err != nil {
		return err
	}
	replay := time.After(30 * time.Second)
	// Baselines are connection-local. Reattach from the old cursor but refresh
	// all rows once before installing the new subscription's own baseline.
	var current *View
	pendingReady := false
	read := true
	for {
		if read {
			v, err := LoadView(ctx, c, session, id, current)
			if err != nil {
				return err
			}
			if v.Cursor < cursor {
				return errors.New("runtime cursor moved backwards")
			}
			cursor, current, *base = v.Cursor, v, v
			deliver(Update{View: v})
			read = false
		}
		// Replay can invalidate a pending decision in the snapshot we just
		// delivered. Let the consumer request its refresh before enabling UI.
		if pendingReady && len(s.refresh) == 0 && len(box.wake) == 0 && ctx.Err() == nil {
			pendingReady = false
			deliver(Update{State: "ready"})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.Done():
			return ErrDisconnected
		case <-replay:
			return errors.New("session replay timed out")
		case <-s.refresh:
			read = true
		case <-box.wake:
			events, ok := box.take()
			if !ok {
				return errors.New("session subscription interrupted")
			}
			live := events[:0]
			for _, e := range events {
				if e.Kind == "runtime_replay_complete" {
					if replay != nil {
						pendingReady = true
						replay = nil
					}
					continue
				}
				if e.Kind != "command_started" && e.Kind != "command_finished" && e.Cursor > 0 && e.Cursor <= cursor {
					continue
				}
				cursor = max(cursor, e.Cursor)
				live = append(live, e)
			}
			if len(live) > 0 {
				deliver(Update{Events: live})
			}
		}
	}
}
