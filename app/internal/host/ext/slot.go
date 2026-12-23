// Package ext defines application extension contracts and startup bindings.
package ext

import (
	"fmt"
	"slices"
	"strings"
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

// Slot binds once during host construction. After startup, readers share
// the same provider and its original capability declaration.
type Slot[T any] struct {
	entry Entry
	value T
}

func NewSlot[T any](name string) *Slot[T] { return &Slot[T]{entry: Entry{Slot: name}} }

func (s *Slot[T]) Provide(owner string, value T, caps ...Capability) error {
	if strings.TrimSpace(owner) == "" {
		return fmt.Errorf("slot %s: missing owner", s.entry.Slot)
	}
	if s.entry.Owner != "" {
		return fmt.Errorf("slot %s: already provided by %q", s.entry.Slot, s.entry.Owner)
	}
	typ := fmt.Sprintf("%T", value)
	if typed, ok := any(value).(interface{ ExtensionType() string }); ok {
		typ = typed.ExtensionType()
	}
	if typ == "<nil>" && owner == "default" {
		typ = "builtin"
	}
	s.value = value
	s.entry = Entry{Slot: s.entry.Slot, Owner: owner, Type: typ, Capabilities: slices.Clone(caps)}
	return nil
}

func (s *Slot[T]) Get() (T, bool) { return s.value, s.entry.Owner != "" }

func (s *Slot[T]) Entry() Entry {
	e := s.entry
	e.Capabilities = slices.Clone(e.Capabilities)
	return e
}

func (e Entry) Requires(required ...Capability) error {
	if e.Owner == "" {
		return fmt.Errorf("slot %s: no provider", e.Slot)
	}
	for _, want := range required {
		if !slices.Contains(e.Capabilities, want) {
			return fmt.Errorf("slot %s: owner %q lacks capability %q", e.Slot, e.Owner, want)
		}
	}
	return nil
}
