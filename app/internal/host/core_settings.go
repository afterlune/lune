package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

type PermissionMode string

func agentExecutionOptions(options ExecutionOptions) agentloop.ExecutionOptions {
	return agentloop.ExecutionOptions{
		ModelMaxAttempts: options.ModelMaxAttempts, MaxSteps: options.MaxSteps, MaxConcurrency: options.MaxConcurrency,
		ModelTimeout: options.ModelTimeout, ToolTimeout: options.ToolTimeout,
		TokenBudget: options.TokenBudget,
	}
}

func coreExecutionOptions(options agentloop.ExecutionOptions) ExecutionOptions {
	return ExecutionOptions{
		ModelMaxAttempts: options.ModelMaxAttempts, MaxSteps: options.MaxSteps, MaxConcurrency: options.MaxConcurrency,
		ModelTimeout: options.ModelTimeout, ToolTimeout: options.ToolTimeout,
		TokenBudget: options.TokenBudget,
	}
}

func (c *Core) Workspace() string {
	if c == nil {
		return ""
	}
	return c.workspace
}

func (c *Core) WorkspaceIdentity() string {
	if c == nil {
		return ""
	}
	return c.storedWorkspaceIdentity()
}

func (c *Core) StateDir() string {
	if c == nil {
		return ""
	}
	return c.stateDir
}

func profileOptionsMap(models *modelruntime.ProviderCatalog) map[string]ModelOption {
	if models == nil {
		return nil
	}
	profiles := models.Profiles()
	out := make(map[string]ModelOption, len(profiles))
	for id, profile := range profiles {
		out[id] = ModelOption{
			Profile:             id,
			CatalogOrder:        profile.CatalogOrder,
			Provider:            profile.Provider,
			Model:               profile.Model,
			DisplayName:         profile.DisplayName,
			ContextWindow:       profile.ContextWindow,
			SupportsInputImages: profile.SupportsInputImages,
			SupportsInputAudio:  profile.SupportsInputAudio,
			SupportsInputVideo:  profile.SupportsInputVideo,
			SupportsFastMode:    models.SupportsFastMode(profile),
		}
	}
	return out
}

func contextDefaultsFromSnapshot(snap *runtimeSnapshot) ContextDefaults {
	if snap == nil {
		return ContextDefaults{}
	}
	return ContextDefaults{
		ContextWindow:        snap.taskDefaults.ContextWindow,
		ReserveOutputTokens:  snap.taskDefaults.ReserveOutputTokens,
		AutoCompact:          snap.taskDefaults.AutoCompact,
		AutoCompactThreshold: snap.taskDefaults.AutoCompactThreshold,
	}
}

func cloneSessionExtensions(src map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	if len(src) == 0 {
		return nil, nil
	}
	out := make(map[string]json.RawMessage, len(src))
	for key, raw := range src {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(key) != key {
			return nil, errors.New("session extension key must be non-empty and unpadded")
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		if !json.Valid(trimmed) {
			return nil, fmt.Errorf("session extension %q must be valid JSON", key)
		}
		out[key] = append(json.RawMessage(nil), trimmed...)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func cloneRawJSONMap(src map[string]json.RawMessage) map[string]json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(src))
	for key, raw := range src {
		out[key] = append(json.RawMessage(nil), raw...)
	}
	return out
}

func (c *Core) resolveTurnSettings(settings SessionSettings, intent TurnSettingsIntent, snap *runtimeSnapshot) (ResolvedTurnSettings, error) {
	extensions, err := cloneSessionExtensions(intent.Extensions)
	if err != nil {
		return ResolvedTurnSettings{}, err
	}
	intent.Extensions = extensions
	if c.settingsResolver == nil {
		return ResolvedTurnSettings{SessionSettings: settings, Extensions: extensions}, nil
	}
	resolved, err := c.settingsResolver.ResolveTurnSettings(settings, intent, contextDefaultsFromSnapshot(snap), profileOptionsMap(snap.models))
	if err != nil {
		return ResolvedTurnSettings{}, err
	}
	resolved.Extensions, err = cloneSessionExtensions(resolved.Extensions)
	if err != nil {
		return ResolvedTurnSettings{}, err
	}
	return resolved, nil
}

// ListModelProfiles returns configured profiles in stable name order.
func (c *Core) ListModelProfiles() []ModelOption {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return nil
	}
	profiles := snap.models.Profiles()
	options := make([]ModelOption, 0, len(profiles))
	for id, profile := range profiles {
		m := profile.Model
		if m == "" {
			m = profile.Model
		}
		options = append(options, ModelOption{
			Profile:             id,
			CatalogOrder:        profile.CatalogOrder,
			Provider:            profile.Provider,
			Model:               m,
			DisplayName:         profile.DisplayName,
			ContextWindow:       profile.ContextWindow,
			SupportsInputImages: profile.SupportsInputImages,
			SupportsInputAudio:  profile.SupportsInputAudio,
			SupportsInputVideo:  profile.SupportsInputVideo,
			SupportsFastMode:    snap.models.SupportsFastMode(profile),
		})
	}
	sort.Slice(options, func(i, j int) bool { return options[i].Profile < options[j].Profile })
	return options
}

// ModelSupportsFastMode reports the capability of the profile, or of the
// configured default when no session profile has been chosen yet.
func (c *Core) ModelSupportsFastMode(profileID string) bool {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return false
	}
	if profileID == "" {
		profileID = snap.models.DefaultModel()
	}
	profile, found := snap.models.Profile(profileID)
	return found && snap.models.SupportsFastMode(profile)
}

// DefaultModelProfile identifies the default even when providers share a model name.
func (c *Core) DefaultModelProfile() string {
	if snap := c.currentConfig(); snap != nil && snap.models != nil {
		return snap.models.DefaultModel()
	}
	return ""
}

// DefaultModel returns the default configured model name or profile.
func (c *Core) DefaultModel() string {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return ""
	}
	defaultProfile := snap.models.DefaultModel()
	if profile, ok := snap.models.Profile(defaultProfile); ok && profile.Model != "" {
		return profile.Model
	}
	return defaultProfile
}

// ModelForSession returns the configured model name for the session,
// or the default model if none is explicitly configured on the session.
func (c *Core) ModelForSession(ctx context.Context, sessionID string) string {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return ""
	}
	profileName := ""
	if sessionID != "" && ctx != nil {
		if sess, err := c.GetSession(ctx, sessionID); err == nil && sess.Settings.ModelProfile != "" {
			profileName = sess.Settings.ModelProfile
		}
	}
	if profileName == "" {
		profileName = snap.models.DefaultModel()
	}
	if profile, ok := snap.models.Profile(profileName); ok && profile.Model != "" {
		return profile.Model
	}
	return profileName
}

// SetSessionSettings replaces the per-session overrides used by future tasks.
// A paused task continues with the settings saved in its checkpoint.
func (c *Core) SetSessionSettings(ctx context.Context, sessionID string, settings SessionSettings) error {
	if c == nil || ctx == nil || sessionID == "" {
		return errors.New("core, context, and session id are required")
	}
	settings, err := c.normalizeSessionSettings(settings)
	if err != nil {
		return err
	}
	return c.withSessionLock(sessionID, func() error {
		return c.setSessionSettingsOwned(ctx, sessionID, settings)
	})
}

// SetSessionPermissionMode changes only the selected session's permission
// preference. Accepted turns retain the permission mode recorded at enqueue.
func (c *Core) SetSessionPermissionMode(ctx context.Context, sessionID string, mode PermissionMode) error {
	if c == nil || ctx == nil || sessionID == "" {
		return errors.New("core, context, and session id are required")
	}
	if err := c.validatePermissionOverride(string(mode)); err != nil || mode == "" {
		if err == nil {
			err = errors.New("permission mode is required")
		}
		return err
	}
	return c.withSessionLock(sessionID, func() error {
		saved, err := c.GetSession(ctx, sessionID)
		if err != nil {
			return err
		}
		settings := saved.Settings
		settings.PermissionMode = string(mode)
		settings, err = c.normalizeSessionSettings(settings)
		if err != nil {
			return err
		}
		// Serialize the saved preference and release of a temporary launch
		return c.setSessionSettingsOwned(ctx, sessionID, settings)
	})
}

func (c *Core) setSessionSettingsOwned(ctx context.Context, sessionID string, settings SessionSettings) error {
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return c.sessions.UpdateSettings(ctx, sessionID, c.workspace, data)
}

func (c *Core) ProjectContextDefaults() ContextDefaults {
	snap := c.currentConfig()
	if snap == nil {
		return ContextDefaults{}
	}
	return ContextDefaults{
		ContextWindow: snap.taskDefaults.ContextWindow, ReserveOutputTokens: snap.taskDefaults.ReserveOutputTokens,
		AutoCompact: snap.taskDefaults.AutoCompact, AutoCompactThreshold: snap.taskDefaults.AutoCompactThreshold,
	}
}

func (c *Core) resolvedAttachmentLimits() modelruntime.AttachmentLimits {
	if snap := c.currentConfig(); snap != nil {
		return snap.attachmentLimits.Resolved()
	}
	return projectconfig.AttachmentLimits{}.Resolved()
}

func (c *Core) ProjectAttachmentLimits() AttachmentLimits {
	limits := projectconfig.AttachmentLimits{}
	if snap := c.currentConfig(); snap != nil {
		limits = snap.attachmentLimits
	}
	if limits.MaxFiles <= 0 {
		limits.MaxFiles = DefaultAttachmentMaxFiles
	}
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = DefaultAttachmentMaxFileBytes
	}
	if limits.MaxTotalBytes <= 0 {
		limits.MaxTotalBytes = DefaultAttachmentMaxTotalBytes
	}
	return AttachmentLimits{
		MaxFiles: limits.MaxFiles, MaxFileBytes: limits.MaxFileBytes, MaxTotalBytes: limits.MaxTotalBytes,
	}
}

func validEffort(effort string) bool {
	switch effort {
	case "", publicmodel.ReasoningEffortNone, publicmodel.ReasoningEffortMinimal, publicmodel.ReasoningEffortLow,
		publicmodel.ReasoningEffortMedium, publicmodel.ReasoningEffortHigh, publicmodel.ReasoningEffortXHigh, publicmodel.ReasoningEffortMax:
		return true
	}
	return false
}

func (c *Core) normalizeSessionModelSettingsWithCatalog(models *modelruntime.ProviderCatalog, settings SessionSettings) (SessionSettings, error) {
	if models == nil {
		return SessionSettings{}, errors.New("model catalog is unavailable")
	}
	if settings.ModelProfile == "" {
		settings.ModelProfile = models.DefaultModel()
	}
	if _, ok := models.Profile(settings.ModelProfile); !ok {
		return SessionSettings{}, fmt.Errorf("unknown model profile %q", settings.ModelProfile)
	}
	effort := strings.TrimSpace(settings.ReasoningEffort)
	if !validEffort(effort) {
		return SessionSettings{}, fmt.Errorf("unsupported reasoning effort %q", settings.ReasoningEffort)
	}
	settings.ReasoningEffort = effort
	if settings.PermissionMode != "" {
		if err := c.validatePermissionOverride(settings.PermissionMode); err != nil {
			return SessionSettings{}, err
		}
	}
	return settings, nil
}

func (c *Core) normalizeSessionSettings(settings SessionSettings) (SessionSettings, error) {
	snap := c.currentConfig()
	return c.normalizeSessionSettingsWithSnapshot(snap, settings)
}

func (c *Core) normalizeSessionSettingsWithSnapshot(snap *runtimeSnapshot, settings SessionSettings) (SessionSettings, error) {
	if snap == nil {
		return SessionSettings{}, errors.New("core configuration snapshot is unavailable")
	}
	settings, err := c.normalizeSessionModelSettingsWithCatalog(snap.models, settings)
	if err != nil {
		return SessionSettings{}, err
	}
	clonedExt, err := cloneSessionExtensions(settings.Extensions)
	if err != nil {
		return SessionSettings{}, err
	}
	settings.Extensions = clonedExt
	if settings.ContextWindow != nil && *settings.ContextWindow < 0 {
		return SessionSettings{}, errors.New("contextWindow override must not be negative")
	}
	if settings.ReserveOutputTokens != nil && *settings.ReserveOutputTokens < 0 {
		return SessionSettings{}, errors.New("reserveOutputTokens override must not be negative")
	}
	if settings.AutoCompactThreshold != nil && (math.IsNaN(*settings.AutoCompactThreshold) || math.IsInf(*settings.AutoCompactThreshold, 0) ||
		*settings.AutoCompactThreshold <= 0 || *settings.AutoCompactThreshold > 1) {
		return SessionSettings{}, errors.New("autoCompactThreshold override must be greater than 0 and at most 1")
	}
	profile, _ := snap.models.Profile(settings.ModelProfile)
	if _, err := modelBudget(snap.taskDefaults, settings, profile.ContextWindow); err != nil {
		return SessionSettings{}, err
	}
	if len(settings.Extensions) > 0 && c.settingsResolver == nil {
		keys := make([]string, 0, len(settings.Extensions))
		for key := range settings.Extensions {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return SessionSettings{}, fmt.Errorf("session extension %q is configured, but no session settings resolver is wired for it", keys[0])
	}
	if c.settingsResolver != nil {
		if err := c.settingsResolver.ValidateSessionSettings(settings, contextDefaultsFromSnapshot(snap), profileOptionsMap(snap.models)); err != nil {
			return SessionSettings{}, err
		}
	}
	return settings, nil
}

func (c *Core) resolveTaskSettings(settings SessionSettings) (taskSettings, error) {
	snap := c.currentConfig()
	var defaults taskSettings
	if snap != nil {
		defaults = snap.taskDefaults
	}
	return resolveTaskSettingsFromDefaults(defaults, settings)
}

func resolveTaskSettingsFromDefaults(effective taskSettings, settings SessionSettings) (taskSettings, error) {
	if settings.ContextWindow != nil {
		effective.ContextWindow = *settings.ContextWindow
	}
	if settings.ReserveOutputTokens != nil {
		effective.ReserveOutputTokens = *settings.ReserveOutputTokens
	}
	if settings.AutoCompact != nil {
		effective.AutoCompact = *settings.AutoCompact
	}
	if settings.AutoCompactThreshold != nil {
		effective.AutoCompactThreshold = *settings.AutoCompactThreshold
	}
	if effective.AutoCompact && effective.AutoCompactThreshold == 0 {
		effective.AutoCompactThreshold = projectconfig.DefaultAutoCompactThreshold
	}
	if effective.ContextWindow < 0 {
		return taskSettings{}, errors.New("contextWindow must not be negative")
	}
	if effective.ReserveOutputTokens < 0 {
		return taskSettings{}, errors.New("reserveOutputTokens must not be negative")
	}
	if effective.ContextWindow > 0 && effective.ReserveOutputTokens >= effective.ContextWindow {
		return taskSettings{}, errors.New("reserveOutputTokens must be smaller than contextWindow")
	}
	if math.IsNaN(effective.AutoCompactThreshold) || math.IsInf(effective.AutoCompactThreshold, 0) ||
		effective.AutoCompactThreshold < 0 || effective.AutoCompactThreshold > 1 {
		return taskSettings{}, errors.New("autoCompactThreshold must be between 0 and 1")
	}
	return effective, nil
}

func taskOptionsFromState(state agentloop.State) agentloop.TaskOptions {
	return agentloop.TaskOptions{
		Conversation:  state.ConversationState(),
		ExecutionID:   state.ExecutionID,
		MaxToolRounds: state.MaxToolRounds, Model: state.ModelOverride, ReasoningEffort: state.ReasoningEffort,
		FastMode: state.FastMode,
		Goal:     state.Goal, PersonalInstructions: state.PersonalInstructions,
		ProjectInstructionsReady: state.ProjectInstructionsReady,
		ProjectInstructions:      append([]agentloop.ProjectInstruction(nil), state.ProjectInstructions...),
		ContextWindow:            state.ContextWindow, ReserveOutputTokens: state.ReserveOutputTokens,
		AutoCompact: state.AutoCompact, AutoCompactThreshold: state.AutoCompactThreshold,
		LastInputTokens:    state.LastInputTokens,
		Execution:          state.Execution,
		PermissionOverride: state.PermissionOverride,
		Extensions:         cloneRawJSONMap(state.Extensions), NoInteractiveDecisions: state.NoInteractiveDecisions,
		ResponseText: clonePublicResponseText(state.ResponseText),
	}
}

func validateResponseText(text *publicmodel.ResponseText) error {
	if text == nil {
		return nil
	}
	switch text.Format.Type {
	case "", publicmodel.TextFormatText, publicmodel.TextFormatJSONObject:
		if len(text.Format.Schema) > 0 && !json.Valid(text.Format.Schema) {
			return errors.New("response text schema must be valid JSON")
		}
		return nil
	case publicmodel.TextFormatJSONSchema:
		if strings.TrimSpace(text.Format.Name) == "" {
			return errors.New("json_schema response text requires a format name")
		}
		if len(text.Format.Schema) == 0 || !json.Valid(text.Format.Schema) {
			return errors.New("json_schema response text requires a valid JSON schema")
		}
		return nil
	default:
		return fmt.Errorf("unsupported response text format %q", text.Format.Type)
	}
}

func clonePublicResponseText(src *publicmodel.ResponseText) *publicmodel.ResponseText {
	if src == nil {
		return nil
	}
	copyValue := *src
	if len(src.Format.Schema) > 0 {
		copyValue.Format.Schema = append(json.RawMessage(nil), src.Format.Schema...)
	} else if src.Format.Schema != nil {
		copyValue.Format.Schema = json.RawMessage{}
	}
	if src.Format.Strict != nil {
		strict := *src.Format.Strict
		copyValue.Format.Strict = &strict
	}
	return &copyValue
}

func validateExecutionOptions(options ExecutionOptions) error {
	if options.ModelMaxAttempts < 0 || options.MaxSteps < 0 || options.MaxConcurrency < 0 || options.TokenBudget < 0 {
		return errors.New("execution limits must not be negative")
	}
	if options.ModelTimeout < 0 || options.ToolTimeout < 0 {
		return errors.New("execution timeouts must not be negative")
	}
	return nil
}

func (c *Core) validatePermissionOverride(mode string) error {
	if mode == "" {
		return nil
	}
	if _, ok := c.PermissionProvider().Resolve(mode); !ok {
		return fmt.Errorf("unsupported task permission override %q", mode)
	}
	return nil
}
func (c *Core) capPermissionMode(a, b PermissionMode) (PermissionMode, error) {
	m, err := c.PermissionProvider().Restrict(string(a), string(b))
	if err != nil {
		return "", err
	}
	if _, ok := c.PermissionProvider().Resolve(m); !ok || m == "" {
		return "", errors.New("invalid permission intersection")
	}
	return PermissionMode(m), nil
}
func mergeExecutionOptions(defaults, overrides ExecutionOptions) ExecutionOptions {
	if overrides.ModelMaxAttempts != 0 {
		defaults.ModelMaxAttempts = overrides.ModelMaxAttempts
	}
	if overrides.MaxSteps != 0 {
		defaults.MaxSteps = overrides.MaxSteps
	}
	if overrides.MaxConcurrency != 0 {
		defaults.MaxConcurrency = overrides.MaxConcurrency
	}
	if overrides.ModelTimeout != 0 {
		defaults.ModelTimeout = overrides.ModelTimeout
	}
	if overrides.ToolTimeout != 0 {
		defaults.ToolTimeout = overrides.ToolTimeout
	}
	if overrides.TokenBudget != 0 {
		defaults.TokenBudget = overrides.TokenBudget
	}
	return defaults
}

func checkpointSettingsVersionError(version int) error {
	return fmt.Errorf("cannot resume task checkpoint with task settings version %d (current version %d); discard it and start a new task", version, agentloop.CurrentTaskSettingsVersion)
}

func (c *Core) PermissionMode() PermissionMode {
	if c == nil {
		return ""
	}
	return PermissionMode(c.registry.PermissionMode())
}

func (c *Core) SetPermissionMode(mode PermissionMode) error {
	if c == nil {
		return errors.New("core is nil")
	}
	return c.registry.SetPermissionMode(tool.PermissionMode(mode))
}

// WindowFor applies explicit limits to a model's capacity. The global window
// is a fallback for catalogs that don't report a capacity.
func (d ContextDefaults) WindowFor(capacity int64, limits ...*int64) int64 {
	for _, limit := range limits {
		if limit != nil && *limit > 0 && (capacity <= 0 || *limit < capacity) {
			capacity = *limit
		}
	}
	if capacity > 0 {
		return capacity
	}
	return d.ContextWindow
}

func modelBudget(defaults taskSettings, settings SessionSettings, capacity int64) (taskSettings, error) {
	window := (ContextDefaults{ContextWindow: defaults.ContextWindow}).WindowFor(capacity, settings.ContextWindow)
	settings.ContextWindow = &window
	return resolveTaskSettingsFromDefaults(defaults, settings)
}

func (c *Core) ModelServiceIdentity(profile string) (string, string, error) {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return "", "", errors.New("model catalog unavailable")
	}
	p, ok := snap.models.Profile(profile)
	if !ok || p.Provider == "" {
		return "", "", errors.New("unknown model profile")
	}
	cfg, ok := snap.models.ProviderConfig(p.Provider)
	if !ok {
		return "", "", errors.New("unknown model provider")
	}
	return p.Provider, modelContextKey(p.Provider, "", cfg), nil
}
