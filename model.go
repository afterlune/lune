package lune

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// AcceptCallIDs returns the execution's updated set only if the entire batch
// has distinct, nonblank IDs. The caller's checkpoint is never modified.
func AcceptCallIDs(seen map[string]bool, ids []string) (map[string]bool, error) {
	next := maps.Clone(seen)
	if next == nil {
		next = make(map[string]bool, len(ids))
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, errors.New("missing tool call ID")
		}
		if next[id] {
			return nil, errors.New("duplicate tool call ID in execution")
		}
		next[id] = true
	}
	return next, nil
}

type Call struct{ ID, Name, Input string }
type Usage struct{ Input, Output, Cached int }
type Turn struct {
	// Continuation is opaque model history. Only a bound model may return it.
	Continuation []byte
	Text         string
	Calls        []Call
	Usage        Usage
}

// Reply belongs to the first entry of a tool batch or to a final
// response with model-specific continuation data.
type Reply struct {
	Text         string
	CallCount    int
	Continuation []byte
}
type Entry struct {
	Reply  *Reply `json:",omitempty"`
	User   Content
	Call   Call
	Output Content
	Final  string
}
type Request struct {
	Instructions string
	Delta        func(string)
	Context      []Entry
	Tools        []Definition
}
type Model interface {
	Next(context.Context, Request) (Turn, error)
}

// BoundModel identifies models whose protocol history cannot be transferred.
// ModelBinding must be stable across restarts and contain no credentials.
type BoundModel interface {
	Model
	ModelBinding() string
}

type ModelFunc func(context.Context, Request) (Turn, error)

func (f ModelFunc) Next(c context.Context, r Request) (Turn, error) { return f(c, r) }

type Definition struct {
	Name, Description string
	Parallel          bool
	Schema            string
	Access            Access
}

type Tool struct {
	Definition
	Run func(context.Context, string) (Content, error)
}

type Config struct {
	Model        Model
	Tools        []Tool
	Instructions string
	Store        Store
	// Authorize is required when tools are enabled. It must return a context
	// derived from ctx with any host grants for this call. Return or wrap
	// ErrPermissionDenied to refuse the call and skip unstarted batch peers.
	// Other errors leave the batch pending for retry. The host owns durable
	// approval decisions.
	Authorize func(ctx context.Context, tool Definition, call Call) (context.Context, error)
	Delta     func(string)
	Limits    Limits
	Defaults  []Tool
	Disabled  []string
}

// Conversation is the portable state for the built-in model and tool adapters.
// Every call has a separate intent and result, including parallel siblings.
type Conversation struct {
	Private                PrivateState `json:",omitzero"`
	ModelBinding           string
	PendingReply           *Reply
	SessionID, ExecutionID string
	History                []Entry
	TurnStart              int
	Batch[Call]
	Receipts     map[string]Receipt
	Definitions  []Definition
	Instructions string
	Usage        Usage
	Answer       string
}

func (s Conversation) Identity() (string, string) { return s.SessionID, s.ExecutionID }

var ErrUnknownOutcome = errors.New("tool batch outcome unknown")

type Limits struct {
	// MaxSteps limits each run or resume. Zero allows unlimited steps.
	MaxSteps                    int
	MaxParallel, MaxOutputBytes int
}

type Receipt struct {
	Private   PrivateReceipt `json:",omitzero"`
	Output    Content
	Completed bool
	Denied    bool
	Manual    bool
}

// OpenSession reloads a conversation. A pending turn must be resumed before
// submitting a new prompt. An owner must exclude concurrent use across hosts.
func OpenSession(ctx context.Context, id string, cfg Config) (*Session[Conversation], error) {
	if cfg.Store == nil {
		return nil, errors.New("opening a session requires a store")
	}
	s, err := NewSession(cfg)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, errors.New("missing session id")
	}
	s.id = id
	cp, err := s.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if err = s.loop.check(cp.State); err != nil {
		return nil, err
	}
	return s, nil
}

func (cfg Config) configure() (Loop[Conversation], error) {
	var h Loop[Conversation]
	if cfg.Model == nil {
		return h, errors.New("model is required")
	}
	if cfg.Store == nil {
		cfg.Store = &Memory{}
	}
	if cfg.Limits.MaxParallel == 0 {
		cfg.Limits.MaxParallel = 1
	}
	if cfg.Limits.MaxOutputBytes == 0 {
		cfg.Limits.MaxOutputBytes = 64 << 10
	}
	if cfg.Limits.MaxSteps < 0 || cfg.Limits.MaxParallel < 1 || cfg.Limits.MaxOutputBytes < 1 {
		return h, errors.New("invalid execution limit")
	}
	tools, defs, err := register(cfg)
	if err != nil {
		return h, err
	}
	if len(tools) > 0 && cfg.Authorize == nil {
		return h, errors.New("registered tools require authorization")
	}
	var binding string
	if m, ok := cfg.Model.(BoundModel); ok {
		binding = m.ModelBinding()
		if binding == "" {
			return h, errors.New("empty model binding")
		}
	}
	h.check = func(s Conversation) error {
		if err := s.Batch.Validate(); err != nil {
			return err
		}
		if s.ModelBinding != binding {
			return errors.New("session is bound to a different model service")
		}
		if s.TurnStart < 0 || s.TurnStart > len(s.History) {
			return errors.New("invalid turn boundary")
		}
		if s.Instructions != cfg.Instructions || !slices.Equal(s.Definitions, defs) {
			return errors.New("session instructions or tool definitions changed")
		}
		return nil
	}
	h.Begin = func(ctx context.Context, id string, input Content, prev *Conversation) (Conversation, error) {
		s := Conversation{ModelBinding: binding, SessionID: id, ExecutionID: newID(), Definitions: slices.Clone(defs), Instructions: cfg.Instructions}
		if prev != nil {
			if err := h.check(*prev); err != nil {
				return s, err
			}
			s.History = prev.History
			s.TurnStart = len(s.History)
		}
		if err := input.Validate(); err != nil {
			return s, err
		}
		if strings.TrimSpace(input.Display()) == "" {
			return s, errors.New("invalid user input")
		}
		s.History = append(s.History, Entry{User: input})
		return s, nil
	}
	h.Fork = func(s Conversation, id string) (Conversation, error) {
		s.SessionID = id
		s.ExecutionID = newID()
		s.Private = PrivateState{}
		s.Receipts = nil
		return s, nil
	}
	h.Answer = func(s Conversation) string { return s.Answer }
	h.Input = func(s *Conversation, text string, _ bool) error {
		s.History = append(s.History, Entry{User: TextContent(text)})
		s.Answer = ""
		return nil
	}
	h.Resolve = func(s *Conversation, id string, out Content) error {
		r, ok := s.Receipts[id]
		if !ok || r.Completed {
			return errors.New("tool is not awaiting resolution")
		}
		if err := out.Validate(); err != nil {
			return err
		}
		if strings.TrimSpace(out.Display()) == "" {
			return errors.New("missing result")
		}
		out = append(Content{Text("Host-supplied result: ")}, out...)
		s.Receipts[id] = Receipt{Completed: true, Manual: true, Output: clipContent(out, cfg.Limits.MaxOutputBytes)}
		return nil
	}
	h.MaxSteps = cfg.Limits.MaxSteps
	h.Checkpoints.Store = cfg.Store
	h.Model = func(ctx context.Context, cp Checkpoint[Conversation]) (StepResult[Conversation], error) {
		s := cp.State
		req := Request{Instructions: cfg.Instructions, Tools: slices.Clone(defs), Delta: func(text string) {
			emitDelta(ctx, text)
			if cfg.Delta != nil {
				cfg.Delta(text)
			}
		}}
		for _, entry := range s.History {
			if err := entry.Output.Validate(); err != nil {
				return StepResult[Conversation]{}, err
			}
			if err := entry.User.Validate(); err != nil {
				return StepResult[Conversation]{}, err
			}
			req.Context = append(req.Context, entry.clone())
		}
		turn, err := cfg.Model.Next(ctx, req)
		if err != nil {
			return StepResult[Conversation]{}, err
		}
		if len(s.Private.Pending) > 0 {
			s.Private = s.Private.Clone()
			for _, entry := range req.Context[s.TurnStart:] {
				if _, ok := s.Private.Pending[entry.Call.ID]; ok {
					s.Private.Delivered(entry.Call.ID, entry.Output.Display())
				}
			}
			s.Private.Pending = nil
		}
		s.Usage.Input += turn.Usage.Input
		s.Usage.Output += turn.Usage.Output
		s.Usage.Cached += turn.Usage.Cached
		if len(turn.Continuation) > 0 && binding == "" {
			return StepResult[Conversation]{}, errors.New("model continuation requires a binding")
		}
		reply := &Reply{CallCount: len(turn.Calls), Continuation: slices.Clone(turn.Continuation)}
		s.Batch = Batch[Call]{PendingCalls: slices.Clone(turn.Calls)}
		if len(s.PendingCalls) > 0 {
			seen := map[string]bool{}
			for _, entry := range s.History[s.TurnStart:] {
				if entry.Call.ID != "" {
					seen[entry.Call.ID] = true
				}
			}
			ids := make([]string, len(s.PendingCalls))
			for i, call := range s.PendingCalls {
				if tools[call.Name].Run == nil {
					return StepResult[Conversation]{}, errors.New("invalid tool call")
				}
				ids[i] = call.ID
			}
			if _, err := AcceptCallIDs(seen, ids); err != nil {
				return StepResult[Conversation]{}, err
			}
			s.Receipts = make(map[string]Receipt)
			reply.Text = turn.Text
			s.PendingReply = reply
		} else {
			if len(reply.Continuation) == 0 {
				reply = nil
			}
			s.Private = PrivateState{}
			s.Answer = turn.Text
			s.History = append(s.History, Entry{Final: turn.Text, Reply: reply})
		}
		return StepResult[Conversation]{State: s, Completed: !s.HasCalls()}, nil
	}
	h.Tools = func(ctx context.Context, cp *Checkpoint[Conversation], store Checkpoints[Conversation]) (StepResult[Conversation], error) {
		return cfg.runBatch(ctx, cp, store, tools)
	}
	return h, nil
}

// runBatch admits a concurrency window but observes outcomes against the
// original reply. A crash never changes the positions of surviving calls.
func (cfg Config) runBatch(ctx context.Context, cp *Checkpoint[Conversation], store Checkpoints[Conversation], tools map[string]Tool) (StepResult[Conversation], error) {
	var zero StepResult[Conversation]
	batch := cp.State.Batch
	if cp.State.Receipts == nil {
		cp.State.Receipts = make(map[string]Receipt)
	}
	if err := batch.Validate(); err != nil {
		return zero, err
	}
	if batch.PendingIndex == len(batch.PendingCalls) {
		cp.State.Batch = Batch[Call]{}
		return StepResult[Conversation]{State: cp.State}, nil
	}
	end := batch.PendingIndex + 1
	if tools[batch.PendingCalls[batch.PendingIndex].Name].Parallel {
		for end < len(batch.PendingCalls) && end-batch.PendingIndex < cfg.Limits.MaxParallel && tools[batch.PendingCalls[end].Name].Parallel {
			end++
		}
	}
	// Recovery is resolved before any newly authorized sibling may start.
	var deniedID string
	for _, call := range batch.PendingCalls[batch.PendingIndex:] {
		if receipt, ok := cp.State.Receipts[call.ID]; ok {
			if !receipt.Completed {
				return zero, fmt.Errorf("%w: %s", ErrUnknownOutcome, call.ID)
			}
			if receipt.Denied {
				deniedID = call.ID
			}
		}
	}
	recorded := func(_ int, c Call) bool { _, ok := cp.State.Receipts[c.ID]; return ok }
	type authorized struct {
		call Call
		ctx  context.Context
	}
	var todo []authorized
	for i, c := range batch.Unstarted(recorded) {
		if deniedID != "" || i >= end {
			break
		}
		t, ok := tools[c.Name]
		if !ok {
			return zero, errors.New("unregistered tool")
		}
		authorizedCtx, err := cfg.Authorize(ctx, t.Definition, c)
		if errors.Is(err, ErrPermissionDenied) {
			// The model response defines the batch. MaxParallel only
			// limits in-flight work, including after a restart.
			deniedID = c.ID
			todo = nil
			break
		}
		if err != nil {
			return zero, err
		}
		if authorizedCtx == nil {
			return zero, errors.New("authorization returned no context")
		}
		if err := authorizedCtx.Err(); err != nil {
			return zero, err
		}
		todo = append(todo, authorized{c, authorizedCtx})
	}
	var mu sync.Mutex
	save := func(ctx context.Context, id string, r Receipt) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if !r.Completed && deniedID != "" {
			return false, nil
		}
		previous, exists := cp.State.Receipts[id]
		cp.State.Receipts[id] = r
		if err := store.Save(ctx, cp); err != nil {
			// A sibling may commit this checkpoint after a failed completion.
			if exists {
				cp.State.Receipts[id] = previous
			} else {
				delete(cp.State.Receipts, id)
			}
			return false, err
		}
		if r.Denied {
			deniedID = id
		}
		return true, nil
	}
	denial := func() Receipt {
		return Receipt{Completed: true, Denied: true, Output: clipContent(TextContent("Error: permission denied."), cfg.Limits.MaxOutputBytes)}
	}
	outputs := Dispatch(ctx, len(todo), cfg.Limits.MaxParallel, func(int) bool { return true }, func(i int) (struct{}, error) {
		c := todo[i].call
		if started, err := save(ctx, c.ID, Receipt{}); !started {
			return struct{}{}, err
		}
		var private PrivateReceipt
		callCtx := context.WithValue(cp.State.Private.Context(todo[i].ctx), invocationKey{}, c)
		callCtx = context.WithValue(callCtx, privateResultKey{}, &private)
		output, err := tools[c.Name].Run(callCtx, c.Input)
		var receipt Receipt
		switch {
		case errors.Is(err, ErrPermissionDenied):
			receipt = denial()
		case err != nil:
			return struct{}{}, err
		default:
			if err := output.Validate(); err != nil {
				return struct{}{}, err
			}
			receipt = Receipt{Completed: true, Private: private, Output: clipContent(output, cfg.Limits.MaxOutputBytes)}
		}
		_, err = save(context.WithoutCancel(ctx), c.ID, receipt)
		return struct{}{}, err
	})
	for _, o := range outputs {
		if o.Err != nil {
			return zero, o.Err
		}
	}
	if len(outputs) != len(todo) {
		return zero, ctx.Err()
	}
	s := cp.State
	if deniedID != "" {
		end = len(batch.PendingCalls)
		for _, c := range batch.Unstarted(recorded) {
			if c.ID == deniedID {
				s.Receipts[c.ID] = denial()
				continue
			}
			s.Receipts[c.ID] = Receipt{Completed: true, Output: clipContent(TextContent("Skipped because another call in this batch was denied."), cfg.Limits.MaxOutputBytes)}
		}
	}
	s.Private = s.Private.Clone()
	s.Batch.Drain(func(i int, c Call) bool {
		r := s.Receipts[c.ID]
		if !r.Completed {
			return false
		}
		if !r.Manual {
			s.Private.Record(c.ID, r.Private)
		}
		s.History = append(s.History, Entry{Call: c, Output: r.Output, Reply: s.PendingReply})
		s.PendingReply = nil
		delete(s.Receipts, c.ID)
		return true
	})
	if s.PendingIndex < end {
		return zero, ErrUnknownOutcome
	}
	if s.PendingIndex == len(s.PendingCalls) {
		s.Batch = Batch[Call]{}
	}
	return StepResult[Conversation]{State: s}, nil
}

// register preserves declaration order. An explicit implementation replaces
// its default before execution. Errors never trigger a second implementation.
func register(cfg Config) (map[string]Tool, []Definition, error) {
	tools := map[string]Tool{}
	var names []string
	for _, group := range [][]Tool{cfg.Defaults, cfg.Tools} {
		seen := map[string]bool{}
		for _, t := range group {
			if strings.TrimSpace(t.Name) == "" || seen[t.Name] || t.Run == nil || t.Schema != "" && !json.Valid([]byte(t.Schema)) {
				return nil, nil, errors.New("invalid or duplicate tool")
			}
			seen[t.Name] = true
			if slices.Contains(cfg.Disabled, t.Name) {
				continue
			}
			if old, ok := tools[t.Name]; !ok {
				names = append(names, t.Name)
			} else if old.Access != t.Access {
				return nil, nil, errors.New("override must preserve access requirements")
			}
			tools[t.Name] = t
		}
	}
	var defs []Definition
	for _, name := range names {
		defs = append(defs, tools[name].Definition)
	}
	return tools, defs, nil
}

func clipContent(parts Content, remaining int) Content {
	// A clipped image must not leave a success message without its payload.
	if parts.MediaBytes() > 0 {
		left := remaining
		for _, p := range parts {
			left -= len(p.Text)
			if p.Media != nil {
				if len(p.Media.Data) > left {
					parts = TextContent("Error: media exceeds the tool output budget")
					break
				}
				left -= len(p.Media.Data)
			}
		}
	}
	var out Content
	for _, p := range parts {
		if p.Media != nil {
			if len(p.Media.Data) > remaining {
				break
			}
			remaining -= len(p.Media.Data)
		} else if len(p.Text) > remaining {
			p.Text = p.Text[:remaining]
			for len(p.Text) > 0 && !utf8.ValidString(p.Text) {
				p.Text = p.Text[:len(p.Text)-1]
			}
			out = append(out, p)
			break
		} else {
			remaining -= len(p.Text)
		}
		out = append(out, p)
	}
	return out.Clone()
}

type invocationKey struct{}

// Invocation reports the current call, or the zero value outside a tool.
func Invocation(ctx context.Context) Call {
	c, _ := ctx.Value(invocationKey{}).(Call)
	return c
}
