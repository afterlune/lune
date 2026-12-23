package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"
)

type Call struct{ ID, Name, Input string }
type Usage struct{ Input, Output, Cached int }
type Turn struct {
	Text  string
	Calls []Call
	Usage Usage
}
type Entry struct {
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
type ModelFunc func(context.Context, Request) (Turn, error)

func (f ModelFunc) Next(c context.Context, r Request) (Turn, error) { return f(c, r) }

type Definition struct {
	Name, Description string
	Parallel          bool
	Schema            string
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
	// Authorize can further restrict the explicitly registered tools.
	Authorize                             func(context.Context, Call) error
	Delta                                 func(string)
	MaxSteps, MaxParallel, MaxOutputBytes int
}

// Conversation is the portable state for the built-in model and tool adapters.
// A started batch with missing receipts is never automatically repeated.
type Conversation struct {
	SessionID, ExecutionID string
	History                []Entry
	Pending                []Call
	Started                bool
	Usage                  Usage
	Answer                 string
}

func (s Conversation) Identity() (string, string) { return s.SessionID, s.ExecutionID }
func (s Conversation) HasCalls() bool             { return len(s.Pending) > 0 }

var ErrUnknownOutcome = errors.New("tool batch outcome unknown")

// NewHarness builds a self-contained agent. Register only trusted tools. Tools
// marked Parallel must be safe to run concurrently with other such tools.
func NewHarness(cfg Config) (Harness[Conversation], error) {
	var h Harness[Conversation]
	if cfg.Model == nil {
		return h, errors.New("model is required")
	}
	if cfg.Store == nil {
		cfg.Store = &Memory{}
	}
	if cfg.MaxSteps == 0 {
		cfg.MaxSteps = 64
	}
	if cfg.MaxParallel == 0 {
		cfg.MaxParallel = 1
	}
	if cfg.MaxOutputBytes == 0 {
		cfg.MaxOutputBytes = 64 << 10
	}
	if cfg.MaxSteps < 1 || cfg.MaxParallel < 1 || cfg.MaxOutputBytes < 1 {
		return h, errors.New("invalid execution limit")
	}
	tools := map[string]Tool{}
	var defs []Definition
	for _, t := range cfg.Tools {
		if strings.TrimSpace(t.Name) == "" || tools[t.Name].Run != nil || t.Run == nil || t.Schema != "" && !json.Valid([]byte(t.Schema)) {
			return h, errors.New("invalid or duplicate tool")
		}
		defs = append(defs, t.Definition)
		tools[t.Name] = t
	}
	h.MaxSteps = cfg.MaxSteps
	h.Session.Store = cfg.Store
	h.Model = func(ctx context.Context, cp Checkpoint[Conversation]) (StepResult[Conversation], error) {
		s := cp.State
		req := Request{Instructions: cfg.Instructions, Tools: slices.Clone(defs), Delta: cfg.Delta}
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
		s.Usage.Input += turn.Usage.Input
		s.Usage.Output += turn.Usage.Output
		s.Usage.Cached += turn.Usage.Cached
		s.Pending = slices.Clone(turn.Calls)
		seen := map[string]bool{}
		for _, e := range s.History {
			seen[e.Call.ID] = true
		}
		for _, call := range s.Pending {
			if call.ID == "" || seen[call.ID] || tools[call.Name].Run == nil {
				return StepResult[Conversation]{}, errors.New("invalid tool call")
			}
			seen[call.ID] = true
		}
		if len(s.Pending) == 0 {
			s.Answer = turn.Text
			s.History = append(s.History, Entry{Final: turn.Text})
		}
		return StepResult[Conversation]{State: s, Completed: !s.HasCalls()}, nil
	}
	h.Tools = func(ctx context.Context, cp *Checkpoint[Conversation], session Session[Conversation]) (StepResult[Conversation], error) {
		var zero StepResult[Conversation]
		if cp.State.Started {
			return zero, ErrUnknownOutcome
		}
		pending := cp.State.Pending
		n := 1
		if tools[pending[0].Name].Parallel {
			for n < len(pending) && n < cfg.MaxParallel && tools[pending[n].Name].Parallel {
				n++
			}
		}
		for _, c := range pending[:n] {
			if tools[c.Name].Run == nil {
				return zero, errors.New("unregistered tool")
			}
			if cfg.Authorize != nil {
				if err := cfg.Authorize(ctx, c); err != nil {
					return zero, err
				}
			}
		}
		cp.State.Started = true
		if err := session.Save(ctx, cp); err != nil {
			return zero, err
		}
		outputs := Dispatch(ctx, n, n, func(int) bool { return true }, func(i int) (Content, error) {
			c := pending[i]
			output, err := tools[c.Name].Run(ctx, c.Input)
			if err != nil {
				return nil, err
			}
			if err := output.Validate(); err != nil {
				return nil, err
			}
			return clipContent(output, cfg.MaxOutputBytes), nil
		})
		if len(outputs) != n {
			return zero, ctx.Err()
		}
		s := cp.State
		for i, o := range outputs {
			if o.Err != nil {
				return zero, o.Err
			}
			s.History = append(s.History, Entry{Call: pending[i], Output: o.Output})
		}
		s.Started = false
		s.Pending = pending[n:]
		return StepResult[Conversation]{State: s}, nil
	}
	return h, nil
}

func clipContent(parts Content, remaining int) Content {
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
