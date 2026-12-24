package core

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/observe"
	profiles "github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// Capability is a provider-declared guarantee that can be required at startup.
// It is an alias so implementations can declare Capabilities() []core.Capability.
type Capability = ext.Capability

// ExtensionDiagnostic describes the selected provider for one runtime slot.
type ExtensionDiagnostic = ext.Entry

// extensionSet is the single source for replaceable runtime implementations.
// The values read from these slots are the values passed to the live runtime.
type extensionSet struct {
	beforeFinalizeHooks []ext.BeforeFinalizeHook
	turnScopes          []ext.TurnScope
	attemptHooks        []ext.AttemptHook
	turnObservers       []ext.TurnObserver
	contextContributors []ext.ContextContributor
	shutdownHooks       []ext.ShutdownHook

	sessions     *ext.Slot[storage.SessionStore]
	lease        *ext.Slot[storage.LeaseGuard]
	executor     *ext.Slot[publictool.CommandExecutor]
	profiles     *ext.Slot[profiles.Provider]
	settings     *ext.Slot[SessionSettingsResolver]
	permission   *ext.Slot[publictool.PermissionPolicy]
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
		beforeFinalizeHooks: slices.Clone(config.BeforeFinalizeHooks),
		turnScopes:          slices.Clone(config.TurnScopes),
		attemptHooks:        slices.Clone(config.AttemptHooks),
		turnObservers:       slices.Clone(config.TurnObservers),
		contextContributors: slices.Clone(config.ContextContributors),
		shutdownHooks:       slices.Clone(config.ShutdownHooks),
		sessions:            ext.NewSlot[storage.SessionStore]("storage.session"),

		lease:        ext.NewSlot[storage.LeaseGuard]("storage.lease"),
		executor:     ext.NewSlot[publictool.CommandExecutor]("exec.command"),
		profiles:     ext.NewSlot[profiles.Provider]("policy.profiles"),
		settings:     ext.NewSlot[SessionSettingsResolver]("session.settings"),
		permission:   ext.NewSlot[publictool.PermissionPolicy]("policy.permission"),
		compactor:    ext.NewSlot[ContextCompactor]("context.compactor"),
		instructions: ext.NewSlot[InstructionProvider]("context.instructions"),
		context:      ext.NewSlot[RuntimeContextBuilder]("context.builder"),
		retry:        ext.NewSlot[ModelRetryPolicy]("policy.retry"),
		tracer:       ext.NewSlot[observe.Tracer]("observe.tracer"),
	}

	owners := make(map[string]bool)
	for _, scope := range set.turnScopes {
		if scope.Key == "" || scope.Key != strings.TrimSpace(scope.Key) || scope.Check == nil || scope.CheckFork == nil || owners[scope.Key] {
			return nil, fmt.Errorf("invalid or duplicate turn scope %q", scope.Key)
		}
		owners[scope.Key] = true
	}

	if config.SessionSettingsResolver != nil && isNil(config.SessionSettingsResolver) {
		return nil, fmt.Errorf("nil session settings resolver")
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
		func() error { return provideConfigured(set.settings, config.SessionSettingsResolver) },
		func() error { return provideDefaultFallback(set.lease, config.LeaseGuard) },
		func() error { return provideConfigured(set.executor, config.CommandExecutor) },
		func() error { return provideDefaultFallback(set.permission, config.PermissionPolicy) },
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
	return slot.Provide(owner, value, normalizeCapabilities(caps)...)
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
	slots := make(map[string]ExtensionDiagnostic)
	for _, entry := range s.entries() {
		slots[entry.Slot] = entry
	}
	keys := make([]string, 0, len(required))
	for name := range required {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	for _, name := range keys {
		entry, ok := slots[name]
		if !ok {
			return fmt.Errorf("unknown extension slot %q", name)
		}
		if err := entry.Requires(required[name]...); err != nil {
			return err
		}
	}
	return nil
}

func (s *extensionSet) entries() []ExtensionDiagnostic {
	return []ExtensionDiagnostic{
		s.sessions.Entry(), s.lease.Entry(),
		s.executor.Entry(), s.profiles.Entry(), s.permission.Entry(), s.settings.Entry(),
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
