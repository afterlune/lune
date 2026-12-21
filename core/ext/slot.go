// Package ext gives Core's kernel provider slots a single shape: a named slot,
// an owning provider, an optional capability set, and a dispose function.
//
// Core wires replaceable kernel capabilities (storage, command executor, policy,
// context, observability) through Slots so startup can report who supplied what
// and refuse a provider that lacks a required capability. Higher-level tool and
// feature composition lives explicitly in host/preset code.
package ext

import (
	"fmt"
	"slices"
	"sync"
)

// Capability describes something a provider can guarantee, for example
// "exec-allowlist" or "network-deny". Slots compare capabilities by exact name.
type Capability = string

// Entry is a point-in-time view of a slot for diagnostics.
type Entry struct {
	Slot         string
	Owner        string
	Type         string
	Capabilities []Capability
}

type provider[T any] struct {
	owner    string
	value    T
	caps     []Capability
	previous *provider[T]
	disposed bool
}

// Slot holds the current provider and its replaceable predecessors.
type Slot[T any] struct {
	name string

	mu      sync.RWMutex
	current *provider[T]
}

// NewSlot creates an empty slot with a stable diagnostic name.
func NewSlot[T any](name string) *Slot[T] {
	return &Slot[T]{name: name}
}

// Name reports the slot name used in diagnostics and errors.
func (s *Slot[T]) Name() string { return s.name }

// Provide installs value as the current provider for owner.
//
// Reusing an active owner is an error: replacements must use a distinct owner
// so diagnostics stay truthful. Disposing a provider restores the nearest
// active predecessor. A provider disposed while shadowed will not reappear.
func (s *Slot[T]) Provide(owner string, value T, caps ...Capability) (func(), error) {
	if owner == "" {
		return nil, fmt.Errorf("slot %s: owner is required", s.name)
	}
	s.mu.Lock()
	for active := s.current; active != nil; active = active.previous {
		if !active.disposed && active.owner == owner {
			s.mu.Unlock()
			return nil, fmt.Errorf("slot %s: owner %q already provided", s.name, owner)
		}
	}
	entry := &provider[T]{owner: owner, value: value, caps: slices.Clone(caps), previous: s.current}
	s.current = entry
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			entry.disposed = true
			if s.current != entry {
				return
			}
			s.current = entry.previous
			for s.current != nil && s.current.disposed {
				s.current = s.current.previous
			}
		})
	}, nil
}

// Get returns the current provider and whether one is installed.
func (s *Slot[T]) Get() (T, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		var zero T
		return zero, false
	}
	return s.current.value, true
}

// Owner reports the current provider's owner, or an empty string.
func (s *Slot[T]) Owner() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return ""
	}
	return s.current.owner
}

// Capabilities returns a copy of the current provider's declared capabilities.
func (s *Slot[T]) Capabilities() []Capability {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return nil
	}
	return slices.Clone(s.current.caps)
}

// Requires reports whether the current provider declares every capability.
// A slot with no provider always fails.
func (s *Slot[T]) Requires(required ...Capability) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.current == nil {
		return fmt.Errorf("slot %s: no provider", s.name)
	}
	for _, want := range required {
		if !slices.Contains(s.current.caps, want) {
			return fmt.Errorf("slot %s: owner %q lacks capability %q", s.name, s.current.owner, want)
		}
	}
	return nil
}

// Entry returns a diagnostics snapshot of the slot.
func (s *Slot[T]) Entry() Entry {
	s.mu.RLock()
	entry := Entry{Slot: s.name}
	var value T
	if s.current != nil {
		entry.Owner = s.current.owner
		entry.Capabilities = slices.Clone(s.current.caps)
		value = s.current.value
	}
	s.mu.RUnlock()
	if entry.Owner == "" {
		return entry
	}
	if typed, ok := any(value).(interface{ ExtensionType() string }); ok {
		entry.Type = typed.ExtensionType()
	} else {
		entry.Type = fmt.Sprintf("%T", value)
	}
	if entry.Type == "<nil>" && entry.Owner == "default" {
		entry.Type = "builtin"
	}
	return entry
}
