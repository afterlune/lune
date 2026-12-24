package lune

import (
	"errors"
	"iter"
)

// Batch tracks one model reply. Calls keep their original positions until
// the entire batch is observed, regardless of worker count or restarts.
// The caller owns receipts and persists progress with its conversation.
type Batch[C any] struct {
	PendingCalls []C `json:"pending_calls,omitempty"`
	PendingIndex int `json:"pending_index,omitempty"`
}

// HasCalls includes a drained batch until its owner settles the round.
func (b Batch[C]) HasCalls() bool { return len(b.PendingCalls) > 0 }

// Validate rejects corrupt checkpoint progress before any call can run.
func (b Batch[C]) Validate() error {
	if b.PendingIndex < 0 || b.PendingIndex > len(b.PendingCalls) {
		return errors.New("pending tool-call index is out of range")
	}
	return nil
}

// Unstarted ranges over the remaining calls without a receipt, including
// calls outside the dispatch window. A denial may skip only these calls.
func (b Batch[C]) Unstarted(recorded func(int, C) bool) iter.Seq2[int, C] {
	return func(yield func(int, C) bool) {
		for i := b.PendingIndex; i < len(b.PendingCalls); i++ {
			c := b.PendingCalls[i]
			if !recorded(i, c) && !yield(i, c) {
				return
			}
		}
	}
}

// Drain publishes only the contiguous prefix of available results. Returning
// false leaves the gap and any later completions for the next step.
func (b *Batch[C]) Drain(consume func(int, C) bool) {
	for b.PendingIndex < len(b.PendingCalls) {
		if !consume(b.PendingIndex, b.PendingCalls[b.PendingIndex]) {
			return
		}
		b.PendingIndex++
	}
}
