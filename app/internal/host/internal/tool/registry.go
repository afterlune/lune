package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	profiles "github.com/afterlune/lune/app/internal/host/permissions"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Registry stores tools by their function name.
type Registry struct {
	mu                sync.RWMutex
	logger            *slog.Logger
	tools             map[string]Tool
	toolMetadata      map[string]modelruntime.ToolMetadata
	aliases           map[string][]string
	definitions       map[string]model.FunctionTool
	definitionOrder   []string
	categoryTools     map[string][]string
	categories        map[string]modelruntime.ToolCategory
	categoryOrder     []string
	uncategorized     int
	groups            map[string][]string
	overrideDefaults  map[string]overrideDefaultTool
	eventObserver     ToolEventObserver
	callController    ToolCallController
	interceptors      []publictool.Interceptor
	permissions       *permissionSettings
	workspaceIdentity string
}

type overrideDefaultTool struct {
	owner      string
	tool       Tool
	definition model.FunctionTool
	aliases    []string
}

// ToolEvent describes a tool call. Arguments are transient so clients can build
// a presentation appropriate to their interface; do not log or persist them.
type ToolEvent struct {
	Context      context.Context
	Details      *publictool.ExecutionDetails `json:"-"`
	CallID       string
	InvocationID string
	AttemptID    string
	SessionID    string
	TaskID       string
	RunID        string
	ExecutionID  string
	AgentID      string
	Name         string
	Arguments    json.RawMessage `json:"-"`
	Started      bool
	Duration     time.Duration
	Failed       bool
	Canceled     bool
	Recovered    bool
}

// ToolEventObserver receives tool lifecycle events. Implementations should
// return promptly because tool execution calls the observer synchronously.
type ToolEventObserver func(ToolEvent)

type ToolCallExecution func(context.Context) (model.InputFunctionCallOutput, error)

// ExecutionBinding describes the implementation selected during authorization.
// The controller must persist its fingerprint and retry decision before Run.
type ExecutionBinding struct {
	Fingerprint  string
	RetryAllowed bool
	Delegates    bool
}

type ToolCallController func(context.Context, model.OutputFunctionCall, ExecutionBinding, ToolCallExecution) (model.InputFunctionCallOutput, error)

var _ modelruntime.ToolExecutor = (*Registry)(nil)
var _ modelruntime.CategorizedToolCatalog = (*Registry)(nil)

// ToolRegistration associates a tool with its discovery and safety metadata.
type ToolRegistration struct {
	Tool          Tool
	Metadata      modelruntime.ToolMetadata
	Aliases       []string
	ReplaceSchema bool
}

// PathAccessTool declares the directory scope a filesystem operation will
// access. The registry authorizes it before Run and passes the granted root in
// the call context.
type PathAccessTool interface {
	PathAccessRequest(context.Context, json.RawMessage) (*publictool.PathGrant, error)
}

// RuntimeAvailabilityTool optionally declares whether a registered tool is
// currently usable in the caller's execution context.
type RuntimeAvailabilityTool interface {
	Available(context.Context) bool
}

// ToolAvailabilityStatus explains why a tool is available or blocked under the
// current permission mode and runtime availability.
type ToolAvailabilityStatus uint8

const (
	ToolAvailable ToolAvailabilityStatus = iota
	ToolNotFound
	ToolDeniedByPermissionMode
	ToolUnavailableAtRuntime
)

// RegistryOptions supplies host tools and logger to a tool Registry.
type RegistryOptions struct {
	Provider profiles.Provider
	Tools    []ToolRegistration
	Logger   *slog.Logger
}

func NewRegistry(registrations ...ToolRegistration) (*Registry, error) {
	return NewRegistryWithOptions(RegistryOptions{Tools: registrations})
}

// NewRegistryWithOptions binds the authorization provider before validating
// either startup tools or subsequent changes to this registry.
func NewRegistryWithOptions(opts RegistryOptions) (*Registry, error) {
	logger, registrations := opts.Logger, opts.Tools
	if logger == nil {
		logger = slog.Default()
	}
	provider := opts.Provider
	if provider == nil {
		provider = profiles.Default{}
	}
	if err := profiles.Validate(provider); err != nil {
		return nil, err
	}
	classes, err := profiles.Classes(provider)
	if err != nil {
		return nil, err
	}
	registry := &Registry{
		logger:           logger,
		tools:            make(map[string]Tool, len(registrations)),
		toolMetadata:     make(map[string]modelruntime.ToolMetadata, len(registrations)),
		aliases:          make(map[string][]string, len(registrations)),
		definitions:      make(map[string]model.FunctionTool, len(registrations)),
		categoryTools:    make(map[string][]string),
		overrideDefaults: make(map[string]overrideDefaultTool, len(registrations)),
		permissions:      &permissionSettings{provider: provider, classes: classes, mode: PermissionModeReadOnly},
	}
	for _, registration := range registrations {
		if err := registry.Register(registration); err != nil {
			return nil, err
		}
		name := registration.Tool.Definition().Name
		registry.overrideDefaults[name] = overrideDefaultTool{owner: registration.Metadata.Owner, tool: registration.Tool, definition: registry.definitions[name], aliases: slices.Clone(registration.Aliases)}
	}
	return registry, nil
}

// SetToolEventObserver installs an observer for tool start and finish events.
func (r *Registry) SetToolEventObserver(observer ToolEventObserver) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.eventObserver = observer
	r.mu.Unlock()
}

// SetPermissionPolicy installs a custom PermissionPolicy (and optional
// ToolVisibilityPolicy).
func (r *Registry) SetPermissionPolicy(policy publictool.PermissionPolicy) {
	if r == nil || r.permissions == nil {
		return
	}
	r.permissions.setCustomPolicy(policy)
}

// SetToolInterceptors replaces the middleware chain invoked around authorized
// tool executions.
func (r *Registry) SetToolInterceptors(interceptors []publictool.Interceptor) {
	if r == nil {
		return
	}
	filtered := make([]publictool.Interceptor, 0, len(interceptors))
	for _, item := range interceptors {
		if item != nil {
			filtered = append(filtered, item)
		}
	}
	r.mu.Lock()
	r.interceptors = filtered
	r.mu.Unlock()
}

func (r *Registry) SetToolCallController(controller ToolCallController) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.callController = controller
	r.mu.Unlock()
}

// Close is a no-op for the generic registry; extensions own and close their
// own workspace handles.
func (r *Registry) Close() error {
	return nil
}

func (r *Registry) PermissionMode() PermissionMode {
	if r == nil {
		return PermissionModeFullAccess
	}
	r.mu.RLock()
	permissions := r.permissions
	r.mu.RUnlock()
	return permissions.modeValue()
}

func (r *Registry) SetPermissionMode(mode PermissionMode) error {
	if r == nil {
		return errors.New("tool registry is nil")
	}
	r.mu.RLock()
	permissions := r.permissions
	r.mu.RUnlock()
	if permissions == nil {
		return errors.New("permission settings are unavailable")
	}
	return permissions.setMode(mode)
}

func (r *Registry) SetPermissionApprovalDecisionHandler(handler PermissionApprovalDecisionHandler) {
	if r == nil {
		return
	}
	r.mu.RLock()
	permissions := r.permissions
	r.mu.RUnlock()
	permissions.setApprovalDecisionHandler(handler)
}

// SetWorkspaceIdentity records the opaque host-provided workspace identifier
// bound to session approval fingerprints for this registry.
func (r *Registry) SetWorkspaceIdentity(id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.workspaceIdentity = id
	r.mu.Unlock()
}

// Register adds a tool and its discovery and safety metadata.
func (r *Registry) Register(registration ToolRegistration) error {
	definition, err := r.prepareRegistration(registration)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerPrepared(registration, definition)
}

func (r *Registry) prepareRegistration(registration ToolRegistration) (model.FunctionTool, error) {
	meta := registration.Metadata
	if class := meta.PermissionClass; !class.Builtin() {
		declared, ok := r.permissions.classes[class]
		if !ok {
			return model.FunctionTool{}, fmt.Errorf("%w: undeclared permission class %q", publictool.ErrInvalidTool, class)
		}
		if meta.ReadOnly && !declared.ReadOnly {
			return model.FunctionTool{}, fmt.Errorf("%w: read-only hint conflicts with permission class %q", publictool.ErrInvalidTool, class)
		}
	}
	category := registration.Metadata.Category
	registeredTool := registration.Tool
	if category.Name == "" && category.Description != "" {
		return model.FunctionTool{}, errors.New("tool category description requires a category name")
	}
	if category.Name != "" && category.Name != strings.TrimSpace(category.Name) {
		return model.FunctionTool{}, errors.New("tool category name must not be padded with whitespace")
	}
	if category.Name != "" && strings.TrimSpace(category.Description) == "" {
		return model.FunctionTool{}, errors.New("tool category description must not be empty")
	}
	if registeredTool == nil {
		return model.FunctionTool{}, errors.New("cannot register a nil tool")
	}
	definition := cloneFunctionTool(registeredTool.Definition())
	if definition.Name == "" {
		return model.FunctionTool{}, errors.New("tool name is empty")
	}
	if category.Name != "" && definition.Name == modelruntime.CategorySelectorName {
		return model.FunctionTool{}, errors.New("tool name is reserved: " + definition.Name)
	}
	if !json.Valid(definition.Parameters) {
		return model.FunctionTool{}, errors.New("tool parameters schema is empty or invalid")
	}
	seenAliases := make(map[string]struct{}, len(registration.Aliases))
	for _, alias := range registration.Aliases {
		if alias == "" || alias != strings.TrimSpace(alias) {
			return model.FunctionTool{}, errors.New("tool alias must be nonempty and unpadded")
		}
		if alias == definition.Name {
			return model.FunctionTool{}, fmt.Errorf("tool alias %q duplicates the tool name", alias)
		}
		if alias == modelruntime.CategorySelectorName {
			return model.FunctionTool{}, errors.New("tool alias is reserved: " + alias)
		}
		if _, duplicate := seenAliases[alias]; duplicate {
			return model.FunctionTool{}, fmt.Errorf("tool alias %q is duplicated", alias)
		}
		seenAliases[alias] = struct{}{}
	}

	return definition, nil
}

func (r *Registry) registerPrepared(registration ToolRegistration, definition model.FunctionTool) error {
	category := registration.Metadata.Category

	if category.Name == "" && len(r.categories) > 0 {
		return errors.New("cannot add an uncategorized tool to a categorized registry")
	}
	if category.Name != "" && r.uncategorized > 0 {
		return errors.New("cannot categorize tools in a registry with uncategorized tools")
	}
	if category.Name != "" {
		if existing, exists := r.categories[category.Name]; exists && existing.Description != category.Description {
			return errors.New("tool category description does not match existing category: " + category.Name)
		}
	}
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	if r.toolMetadata == nil {
		r.toolMetadata = make(map[string]modelruntime.ToolMetadata)
	}
	if r.definitions == nil {
		r.definitions = make(map[string]model.FunctionTool)
	}
	if r.categoryTools == nil {
		r.categoryTools = make(map[string][]string)
	}
	if _, exists := r.tools[definition.Name]; exists {
		return errors.New("tool is already registered: " + definition.Name)
	}
	if err := r.validateAliasLocked(category.Name, definition.Name, definition.Name); err != nil {
		return err
	}
	for _, alias := range registration.Aliases {
		if err := r.validateAliasLocked(category.Name, definition.Name, alias); err != nil {
			return err
		}
	}
	r.tools[definition.Name] = registration.Tool
	r.toolMetadata[definition.Name] = registration.Metadata
	if len(registration.Aliases) > 0 {
		if r.aliases == nil {
			r.aliases = make(map[string][]string)
		}
		r.aliases[definition.Name] = slices.Clone(registration.Aliases)
	}
	r.definitions[definition.Name] = definition
	index := sort.SearchStrings(r.definitionOrder, definition.Name)
	r.definitionOrder = append(r.definitionOrder, "")
	copy(r.definitionOrder[index+1:], r.definitionOrder[index:])
	r.definitionOrder[index] = definition.Name
	if category.Name != "" {
		if r.categories == nil {
			r.categories = make(map[string]modelruntime.ToolCategory)
		}
		if _, exists := r.categories[category.Name]; !exists {
			r.categories[category.Name] = category
			r.categoryOrder = append(r.categoryOrder, category.Name)
		}
		r.categoryTools[category.Name] = append(r.categoryTools[category.Name], definition.Name)
	} else {
		r.uncategorized++
	}
	return nil
}

func (r *Registry) validateAliasLocked(category, canonical, alias string) error {
	for name, metadata := range r.toolMetadata {
		if name == canonical {
			continue
		}
		if metadata.Category.Name != category {
			continue
		}
		if name == alias {
			return fmt.Errorf("tool alias %q conflicts with registered tool %q in category %q", alias, name, category)
		}
		// Removing an override must be able to restore the original aliases.
		if slices.Contains(r.aliases[name], alias) || slices.Contains(r.overrideDefaults[name].aliases, alias) {
			return fmt.Errorf("tool alias %q for %q conflicts with alias of %q in category %q", alias, canonical, name, category)
		}
	}
	return nil
}

type groupOverrideMode int

const (
	groupOverrideNone groupOverrideMode = iota
	groupOverrideHost
)

// ReplaceGroup validates and publishes a complete set in one registry update.
// Tools that belong to any other group or were registered individually are reserved.
func (r *Registry) ReplaceGroup(source string, registrations []ToolRegistration) error {
	return r.replaceGroup(source, registrations, groupOverrideNone)
}

// ReplaceGroupWithOverrides validates and publishes a host tool group that may
// both add new custom tools and dynamically override built-in tools. Removing
// or emptying the group restores overridden built-in defaults atomically.
func (r *Registry) ReplaceGroupWithOverrides(source string, registrations []ToolRegistration) error {
	return r.replaceGroup(source, registrations, groupOverrideHost)
}

// RequestCatalog captures a consistent set of definitions, aliases, owners
// and availability checks. Execution always authorizes against the live registry.
func (r *Registry) RequestCatalog() modelruntime.CategorizedToolCatalog {
	r.mu.RLock()
	defer r.mu.RUnlock()
	view := r.cloneCatalogLocked()
	view.permissions = r.permissions
	return view
}

func (r *Registry) cloneCatalogLocked() *Registry {
	staged := &Registry{
		overrideDefaults: maps.Clone(r.overrideDefaults),
		tools:            maps.Clone(r.tools), toolMetadata: maps.Clone(r.toolMetadata), aliases: maps.Clone(r.aliases),
		definitions: maps.Clone(r.definitions), definitionOrder: slices.Clone(r.definitionOrder),
		categories: maps.Clone(r.categories), categoryOrder: slices.Clone(r.categoryOrder),
		categoryTools: make(map[string][]string, len(r.categoryTools)), uncategorized: r.uncategorized,
	}
	for name, entries := range r.categoryTools {
		staged.categoryTools[name] = slices.Clone(entries)
	}
	return staged
}

func (r *Registry) replaceGroup(source string, registrations []ToolRegistration, mode groupOverrideMode) error {
	if source == "" || source != strings.TrimSpace(source) {
		return errors.New("tool source must be nonempty and unpadded")
	}
	definitions := make([]model.FunctionTool, len(registrations))
	names := make([]string, len(registrations))
	seen := make(map[string]bool, len(registrations))
	for i, registration := range registrations {
		definition, err := r.prepareRegistration(registration)
		if err != nil {
			return err
		}
		if seen[definition.Name] {
			return fmt.Errorf("tool is already registered: %s", definition.Name)
		}
		seen[definition.Name] = true
		definitions[i], names[i] = definition, definition.Name
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	previous := r.groups[source]
	if len(previous) == 0 && len(registrations) == 0 {
		return nil
	}
	staged := r.cloneCatalogLocked()
	for _, name := range previous {
		if original, ok := r.overrideDefaults[name]; ok {
			staged.tools[name] = original.tool
			meta := staged.toolMetadata[name]
			meta.Owner = original.owner
			staged.toolMetadata[name] = meta
			staged.definitions[name] = original.definition
			if len(original.aliases) > 0 {
				staged.aliases[name] = slices.Clone(original.aliases)
			} else {
				delete(staged.aliases, name)
			}
		} else {
			staged.unregister(name)
		}
	}
	for i, registration := range registrations {
		name := names[i]
		if registration.Metadata.Owner == "" {
			registration.Metadata.Owner = source
		}
		if mode == groupOverrideHost {
			if original, allowed := r.overrideDefaults[name]; allowed {
				current, next := r.toolMetadata[name], registration.Metadata
				if current.PermissionClass != next.PermissionClass || current.ReadOnly != next.ReadOnly || current.Delegates != next.Delegates {
					return fmt.Errorf("%w: override changes permission boundary of %q", publictool.ErrInvalidTool, name)
				}
				for _, alias := range registration.Aliases {
					if err := staged.validateAliasLocked(r.toolMetadata[name].Category.Name, name, alias); err != nil {
						return err
					}
				}
				for otherSource, groupNames := range r.groups {
					if otherSource != source && slices.Contains(groupNames, name) {
						return fmt.Errorf("built-in tool %q is already provided by another tool group", name)
					}
				}
				staged.tools[name] = registration.Tool
				meta := staged.toolMetadata[name]
				meta.Owner = next.Owner
				staged.toolMetadata[name] = meta
				if !registration.ReplaceSchema {
					definitions[i].Parameters = original.definition.Parameters
					definitions[i].Strict = original.definition.Strict
				}
				staged.definitions[name] = definitions[i]
				staged.aliases[name] = slices.Clone(registration.Aliases)
				continue
			}
		}
		if err := staged.registerPrepared(registration, definitions[i]); err != nil {
			return err
		}
	}
	r.tools, r.toolMetadata = staged.tools, staged.toolMetadata
	r.definitions, r.definitionOrder = staged.definitions, staged.definitionOrder
	r.categories, r.categoryOrder = staged.categories, staged.categoryOrder
	r.categoryTools, r.uncategorized = staged.categoryTools, staged.uncategorized
	r.aliases = staged.aliases
	if len(registrations) == 0 {
		delete(r.groups, source)
	} else {
		if r.groups == nil {
			r.groups = make(map[string][]string)
		}
		r.groups[source] = names
	}
	return nil
}

// Unregister removes a dynamically managed tool and drops its category when
// the category no longer contains any registered tools.
func (r *Registry) Unregister(name string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, names := range r.groups {
		if slices.Contains(names, name) {
			return false
		}
	}
	if !r.unregister(name) {
		return false
	}
	delete(r.overrideDefaults, name)
	return true
}

func (r *Registry) unregister(name string) bool {
	if _, exists := r.tools[name]; !exists {
		return false
	}
	categoryName := r.toolMetadata[name].Category.Name
	if categoryName == "" && r.uncategorized > 0 {
		r.uncategorized--
	}
	delete(r.tools, name)
	delete(r.toolMetadata, name)
	delete(r.aliases, name)
	delete(r.definitions, name)
	for index, existing := range r.definitionOrder {
		if existing == name {
			r.definitionOrder = append(r.definitionOrder[:index], r.definitionOrder[index+1:]...)
			break
		}
	}
	if categoryName != "" {
		for index, existing := range r.categoryTools[categoryName] {
			if existing == name {
				r.categoryTools[categoryName] = append(r.categoryTools[categoryName][:index], r.categoryTools[categoryName][index+1:]...)
				break
			}
		}
		for _, metadata := range r.toolMetadata {
			if metadata.Category.Name == categoryName {
				return true
			}
		}
		delete(r.categories, categoryName)
		delete(r.categoryTools, categoryName)
		for index, existing := range r.categoryOrder {
			if existing == categoryName {
				r.categoryOrder = append(r.categoryOrder[:index], r.categoryOrder[index+1:]...)
				break
			}
		}
	}
	return true
}

// ToolMetadata returns the registration metadata for a tool.
func (r *Registry) ToolMetadata(name string) (modelruntime.ToolMetadata, bool) {
	if r == nil {
		return modelruntime.ToolMetadata{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	metadata, ok := r.toolMetadata[name]
	return metadata, ok
}

// ResolveToolNames resolves an exact tool name or a declared alias inside one
// category. It never applies prefix, suffix, or other name heuristics.
func (r *Registry) ResolveToolNames(category, requested string) []string {
	if r == nil || requested == "" {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if metadata, ok := r.toolMetadata[requested]; ok && metadata.Category.Name == category {
		return []string{requested}
	}
	for name, metadata := range r.toolMetadata {
		if metadata.Category.Name != category {
			continue
		}
		for _, alias := range r.aliases[name] {
			if alias == requested {
				return []string{name}
			}
		}
	}
	return nil
}

// ToolVisible reports whether the active permission mode allows the tool
// directly or permits it after approval.
func (r *Registry) ToolVisible(name string) bool {
	return r.ToolVisibleForMode(name, "")
}

// ToolVisibleForMode reports whether a tool is available under the supplied
// task-scoped mode. An empty mode uses the registry's active mode.
func (r *Registry) ToolVisibleForMode(name, mode string) bool {
	metadata, ok := r.ToolMetadata(name)
	if !ok {
		return false
	}
	r.mu.RLock()
	permissions := r.permissions
	r.mu.RUnlock()
	return r.permissionAllowsTool(nil, name, mode, metadata, permissions)
}

// ToolAvailability evaluates whether a tool is usable under the supplied mode
// and runtime availability.
func (r *Registry) ToolAvailability(ctx context.Context, name, mode string) ToolAvailabilityStatus {
	if r == nil {
		return ToolNotFound
	}
	r.mu.RLock()
	registeredTool, exists := r.tools[name]
	metadata := r.toolMetadata[name]
	permissions := r.permissions
	fallbackTool := r.overrideDefaults[name].tool
	r.mu.RUnlock()
	if !exists {
		return ToolNotFound
	}
	if !r.permissionAllowsTool(ctx, name, mode, metadata, permissions) {
		return ToolDeniedByPermissionMode
	}
	if !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return ToolUnavailableAtRuntime
	}
	return ToolAvailable
}

func (r *Registry) permissionAllowsTool(ctx context.Context, name, mode string, metadata modelruntime.ToolMetadata, permissions *permissionSettings) bool {
	effectiveMode := mode
	if effectiveMode == "" {
		effectiveMode = string(permissionModeFromRegistry(ctx, permissions))
	}
	profile, ok := permissions.provider.Resolve(effectiveMode)
	if !ok {
		return false
	}
	ceiling := executionMode(profile)
	if !permissions.permitsClass(ceiling, metadata) {
		return false
	}
	defaultVisible := !metadata.PermissionClass.Builtin() || permissionPolicy(ceiling, metadata.PermissionClass) != permissionDenied
	if !profiles.IsDefault(permissions.provider) && profile.WriteWorkspace {
		defaultVisible = true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if vp, ok := permissions.provider.(publictool.ToolVisibilityPolicy); ok && !vp.ToolVisible(ctx, name, publicMetadata(metadata), effectiveMode, defaultVisible) {
		return false
	}
	if vp, ok := permissions.customPolicyValue().(publictool.ToolVisibilityPolicy); ok {
		return vp.ToolVisible(ctx, name, publicMetadata(metadata), effectiveMode, defaultVisible)
	}
	return defaultVisible
}

func toolRuntimeAvailable(ctx context.Context, registeredTool, fallbackTool Tool) bool {
	if avail, ok := registeredTool.(RuntimeAvailabilityTool); ok {
		if avail.Available(ctx) {
			return true
		}
		if fallbackAvail, ok := fallbackTool.(RuntimeAvailabilityTool); ok {
			return fallbackAvail.Available(ctx)
		}
		return false
	}
	return true
}

// Definitions returns function-tool definitions suitable for ResponseRequest.Tools.
func (r *Registry) Definitions() []model.ResponseTool {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	definitions := make([]model.ResponseTool, len(r.definitionOrder))
	for i, name := range r.definitionOrder {
		definitions[i] = cloneFunctionTool(r.definitions[name])
	}
	r.mu.RUnlock()
	return definitions
}

// Categories returns categories in registration order.
func (r *Registry) Categories() []modelruntime.ToolCategory {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	categories := make([]modelruntime.ToolCategory, len(r.categoryOrder))
	for i, name := range r.categoryOrder {
		categories[i] = r.categories[name]
	}
	return categories
}

// DefinitionsForCategory returns function definitions in registration order.
func (r *Registry) DefinitionsForCategory(category string) []model.ResponseTool {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	names := r.categoryTools[category]
	definitions := make([]model.ResponseTool, len(names))
	for i, name := range names {
		definitions[i] = cloneFunctionTool(r.definitions[name])
	}
	r.mu.RUnlock()
	return definitions
}

func cloneFunctionTool(definition model.FunctionTool) model.FunctionTool {
	if len(definition.Parameters) > 0 {
		params := make(json.RawMessage, len(definition.Parameters))
		copy(params, definition.Parameters)
		definition.Parameters = params
	}
	if definition.Strict != nil {
		strict := *definition.Strict
		definition.Strict = &strict
	}
	return definition
}
