package runtime

import (
	"fmt"
	profiles "github.com/afterlune/lune/core/permissions"
	"reflect"
	"slices"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/observe"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
)

// Capability is a provider-declared guarantee that can be required at startup.
// It is an alias so implementations can declare Capabilities() []core.Capability.
type Capability = ext.Capability

// ExtensionDiagnostic describes the selected provider for one runtime slot.
type ExtensionDiagnostic = ext.Entry

// extensionSet is the single source for replaceable runtime implementations.
// The values read from these slots are the values passed to the live runtime.
type extensionSet struct {
	sessions     *ext.Slot[storage.SessionStore]
	graph        *ext.Slot[graphCheckpointStore]
	broker       *ext.Slot[storage.EventBroker]
	lease        *ext.Slot[storage.LeaseGuard]
	control      *ext.Slot[storage.ControlChannel]
	executor     *ext.Slot[publictool.CommandExecutor]
	profiles     *ext.Slot[profiles.Provider]
	permission   *ext.Slot[publictool.PermissionPolicy]
	scheduler    *ext.Slot[SubagentScheduler]
	compactor    *ext.Slot[ContextCompactor]
	instructions *ext.Slot[InstructionProvider]
	context      *ext.Slot[RuntimeContextBuilder]
	retry        *ext.Slot[ModelRetryPolicy]
	tracer       *ext.Slot[observe.Tracer]
}

// capabilityReporter lets a provider declare guarantees it actually enforces.
// Capability names are strings by design, so third-party implementations can
// implement this contract from the public core package.
type capabilityReporter interface {
	Capabilities() []Capability
}

func capabilitiesOf[T any](value T) []Capability {
	if reporter, ok := any(value).(capabilityReporter); ok {
		return normalizeCapabilities(reporter.Capabilities())
	}
	return nil
}

func normalizeCapabilities(capabilities []Capability) []Capability {
	if len(capabilities) == 0 {
		return nil
	}
	result := slices.Clone(capabilities)
	slices.Sort(result)
	return slices.Compact(result)
}

func newExtensionSet(config Config) (*extensionSet, error) {
	set := &extensionSet{
		sessions:     ext.NewSlot[storage.SessionStore]("storage.session"),
		graph:        ext.NewSlot[graphCheckpointStore]("storage.graph"),
		broker:       ext.NewSlot[storage.EventBroker]("storage.broker"),
		lease:        ext.NewSlot[storage.LeaseGuard]("storage.lease"),
		control:      ext.NewSlot[storage.ControlChannel]("storage.control"),
		executor:     ext.NewSlot[publictool.CommandExecutor]("exec.command"),
		profiles:     ext.NewSlot[profiles.Provider]("policy.profiles"),
		permission:   ext.NewSlot[publictool.PermissionPolicy]("policy.permission"),
		scheduler:    ext.NewSlot[SubagentScheduler]("agent.scheduler"),
		compactor:    ext.NewSlot[ContextCompactor]("context.compactor"),
		instructions: ext.NewSlot[InstructionProvider]("context.instructions"),
		context:      ext.NewSlot[RuntimeContextBuilder]("context.builder"),
		retry:        ext.NewSlot[ModelRetryPolicy]("policy.retry"),
		tracer:       ext.NewSlot[observe.Tracer]("observe.tracer"),
	}

	if config.PermissionProvider != nil && isNil(config.PermissionProvider) {
		return nil, fmt.Errorf("nil permission provider")
	}
	if config.PermissionProvider == nil {
		if err := provide(set.profiles, "default", profiles.Provider(profiles.Default{}), "profiles"); err != nil {
			return nil, err
		}
	} else if err := provideConfigured(set.profiles, config.PermissionProvider); err != nil {
		return nil, err
	}
	registrations := []func() error{
		func() error { return provideConfigured(set.sessions, config.SessionStore) },
		func() error {
			if isNil(config.GraphStore) {
				return nil
			}
			return provideConfiguredWithCapabilities(set.graph, newJSONGraphStore(config.GraphStore), capabilitiesOf(config.GraphStore))
		},
		func() error { return provideDefaultFallback(set.broker, config.EventBroker) },
		func() error { return provideDefaultFallback(set.lease, config.LeaseGuard) },
		func() error { return provideConfigured(set.control, config.ControlChannel) },
		func() error { return provideConfigured(set.executor, config.CommandExecutor) },
		func() error { return provideDefaultFallback(set.permission, config.PermissionPolicy) },
		func() error { return provideDefaultFallback(set.scheduler, config.SubagentScheduler) },
		func() error { return provideDefaultFallback(set.compactor, config.ContextCompactor) },
		func() error { return provideDefaultFallback(set.instructions, config.InstructionProvider) },
		func() error { return provideDefaultFallback(set.context, config.RuntimeContextBuilder) },
		func() error { return provideDefaultFallback(set.retry, config.ModelRetryPolicy) },
		func() error {
			if isNil(config.Tracer) {
				return provide(set.tracer, "default", observe.Tracer(observe.NoopTracer{}))
			}
			return provideConfigured(set.tracer, config.Tracer)
		},
	}
	for _, register := range registrations {
		if err := register(); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func provideConfigured[T any](slot *ext.Slot[T], value T) error {
	if isNil(value) {
		return nil
	}
	return provide(slot, "config", value, capabilitiesOf(value)...)
}

func provideConfiguredWithCapabilities[T any](slot *ext.Slot[T], value T, capabilities []Capability) error {
	if isNil(value) {
		return nil
	}
	return provide(slot, "config", value, capabilities...)
}

// Some Core features have a built-in path selected by passing nil to their
// consumer. Register that selection so diagnostics and requirements describe
// the actual fallback rather than an unregistered phantom provider.
func provideDefaultFallback[T any](slot *ext.Slot[T], value T) error {
	if !isNil(value) {
		return provide(slot, "config", value, capabilitiesOf(value)...)
	}
	return provide(slot, "default", value)
}

func provide[T any](slot *ext.Slot[T], owner string, value T, caps ...Capability) error {
	_, err := slot.Provide(owner, value, normalizeCapabilities(caps)...)
	return err
}

func isNil[T any](value T) bool {
	if any(value) == nil {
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

func (s *extensionSet) provideDefaultExecutor(executor publictool.CommandExecutor) error {
	if _, ok := s.executor.Get(); ok {
		return nil
	}
	return provide(s.executor, "default", executor, capabilitiesOf(executor)...)
}

func (s *extensionSet) checkRequirements(required map[string][]Capability) error {
	keys := make([]string, 0, len(required))
	for name := range required {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	for _, name := range keys {
		if err := s.requires(name, required[name]); err != nil {
			return err
		}
	}
	return nil
}

func (s *extensionSet) requires(name string, caps []Capability) error {
	switch name {
	case "storage.session":
		return s.sessions.Requires(caps...)
	case "storage.graph":
		return s.graph.Requires(caps...)
	case "storage.broker":
		return s.broker.Requires(caps...)
	case "storage.lease":
		return s.lease.Requires(caps...)
	case "storage.control":
		return s.control.Requires(caps...)
	case "exec.command":
		return s.executor.Requires(caps...)
	case "policy.profiles":
		return s.profiles.Requires(caps...)
	case "policy.permission":
		return s.permission.Requires(caps...)
	case "agent.scheduler":
		return s.scheduler.Requires(caps...)
	case "context.compactor":
		return s.compactor.Requires(caps...)
	case "context.instructions":
		return s.instructions.Requires(caps...)
	case "context.builder":
		return s.context.Requires(caps...)
	case "policy.retry":
		return s.retry.Requires(caps...)
	case "observe.tracer":
		return s.tracer.Requires(caps...)
	default:
		return fmt.Errorf("unknown extension slot %q", name)
	}
}

func (s *extensionSet) entries() []ExtensionDiagnostic {
	return []ExtensionDiagnostic{
		s.sessions.Entry(), s.graph.Entry(), s.broker.Entry(), s.lease.Entry(),
		s.control.Entry(), s.executor.Entry(), s.profiles.Entry(), s.permission.Entry(), s.scheduler.Entry(),
		s.compactor.Entry(), s.instructions.Entry(), s.context.Entry(), s.retry.Entry(), s.tracer.Entry(),
	}
}

// Diagnostics reports the selected provider and declared guarantees for every
// extension slot in this Core.
func (c *Core) Diagnostics() []ExtensionDiagnostic {
	if c == nil || c.extensions == nil {
		return nil
	}
	return c.extensions.entries()
}
