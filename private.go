package lune

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
)

// PrivateReceipt carries a tool's opaque execution-local observation. It is
// persisted alongside the result, never copied into a model or history entry.
// Use AfterText for observations that depend on the model receiving the text.
type PrivateReceipt struct {
	Key        string
	Value      string
	TextDigest string `json:",omitempty"`
}

// AfterText defers publication until a subsequent model turn has received
// this exact result. Clipping, substitution or omission invalidates it.
func (r PrivateReceipt) AfterText(text string) PrivateReceipt {
	r.TextDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	return r
}

// PrivateState belongs to one execution. Fold only committed receipts in
// call order. Reset it on fork and on completion.
type PrivateState struct {
	Values  map[string]string         `json:",omitempty"`
	Pending map[string]PrivateReceipt `json:",omitempty"`
}

func (s PrivateState) Clone() PrivateState {
	return PrivateState{Values: maps.Clone(s.Values), Pending: maps.Clone(s.Pending)}
}

type privateValuesKey struct{}
type privateResultKey struct{}

// Context exposes prior observations to a tool. The owner must not mutate
// the state while calls are using it.
func (s PrivateState) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, privateValuesKey{}, s.Values)
}

// PrivateValue returns the last accepted observation under key.
func PrivateValue(ctx context.Context, key string) (string, bool) {
	values, _ := ctx.Value(privateValuesKey{}).(map[string]string)
	v, ok := values[key]
	return v, ok
}

// SetPrivateReceipt attaches a private observation to the current SDK tool
// result. Only the final value is saved. Outside a tool invocation it is inert.
func SetPrivateReceipt(ctx context.Context, r PrivateReceipt) {
	if out, ok := ctx.Value(privateResultKey{}).(*PrivateReceipt); ok {
		*out = r
	}
}

// Record folds one result into a checkpoint. A later write supersedes
// observations of the same resource earlier in the batch.
func (s *PrivateState) Record(id string, r PrivateReceipt) {
	if r.Key == "" {
		return
	}
	for call, p := range s.Pending {
		if p.Key == r.Key {
			delete(s.Pending, call)
		}
	}
	if r.TextDigest != "" {
		if s.Pending == nil {
			s.Pending = make(map[string]PrivateReceipt)
		}
		s.Pending[id] = r
		return
	}
	if s.Values == nil {
		s.Values = make(map[string]string)
	}
	s.Values[r.Key] = r.Value
}

// Delivered accepts a result present in the successful model request.
// Callers discard any remaining pending receipts after that request.
func (s *PrivateState) Delivered(id, text string) {
	r, ok := s.Pending[id]
	if !ok {
		return
	}
	delete(s.Pending, id)
	if r.AfterText(text).TextDigest == r.TextDigest {
		r.TextDigest = ""
		s.Record(id, r)
	}
}
