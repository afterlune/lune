// Package ext defines application extension contracts and startup bindings.
package ext

import (
	"fmt"
	"reflect"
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
	if s.entry.Slot == "" || strings.TrimSpace(s.entry.Slot) != s.entry.Slot {
		return fmt.Errorf("invalid slot %q", s.entry.Slot)
	}
	if IsNil(value) && (owner != "default" || any(value) != nil || len(caps) > 0) {
		return fmt.Errorf("slot %s: missing implementation", s.entry.Slot)
	}
	if strings.TrimSpace(owner) == "" || strings.TrimSpace(owner) != owner {
		return fmt.Errorf("slot %s: missing owner", s.entry.Slot)
	}
	if s.entry.Owner != "" {
		return fmt.Errorf("slot %s: already provided by %q", s.entry.Slot, s.entry.Owner)
	}
	for _, cap := range caps {
		if cap == "" || strings.TrimSpace(cap) != cap {
			return fmt.Errorf("slot %s: invalid capability %q", s.entry.Slot, cap)
		}
	}
	caps = slices.Clone(caps)
	slices.Sort(caps)
	typ := fmt.Sprintf("%T", value)
	if typed, ok := any(value).(interface{ ExtensionType() string }); ok {
		typ = typed.ExtensionType()
	}
	if typ == "<nil>" && owner == "default" {
		typ = "builtin"
	}
	s.value = value
	s.entry = Entry{Slot: s.entry.Slot, Owner: owner, Type: typ, Capabilities: slices.Compact(caps)}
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

// IsNil also detects a typed nil hidden in an interface.
func IsNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
