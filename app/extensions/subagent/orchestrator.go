package subagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

// OrchestratorSessionKey identifies the Orchestrator settings payload stored
// inside core.SessionSettings.Extensions.
const OrchestratorSessionKey = "orchestrator"

// RoleModel selects an existing model profile plus an optional context budget
// for that role. Empty effort uses the provider default; nil budget fields
// inherit the session override, the project default, and then the profile window.
type RoleModel struct {
	Profile              string   `json:"profile"`
	Effort               string   `json:"effort,omitempty"`
	ContextWindow        *int64   `json:"context_window,omitempty"`
	AutoCompact          *bool    `json:"auto_compact,omitempty"`
	AutoCompactThreshold *float64 `json:"auto_compact_threshold,omitempty"`
}

// OrchestratorSettings retains the last role choices even when disabled.
type OrchestratorSettings struct {
	Enabled     bool      `json:"enabled,omitempty"`
	Planning    RoleModel `json:"planning"`
	Execution   RoleModel `json:"execution"`
	Subagent    RoleModel `json:"subagent"`
	AutoExecute bool      `json:"auto_execute,omitempty"`
}

// Lead returns the lead role selected for plan or execution turns.
func (o OrchestratorSettings) Lead(plan bool) RoleModel {
	if plan {
		return o.Planning
	}
	return o.Execution
}

// ResolvedBudget represents effective context budget limits resolved for a role.
type ResolvedBudget struct {
	ContextWindow        int64
	ReserveOutputTokens  int64
	AutoCompact          bool
	AutoCompactThreshold float64
}

// ResolvedSubagentRole carries the resolved profile, effort, and budget for subagents.
type ResolvedSubagentRole struct {
	Profile              string
	Effort               string
	Provider             string
	Model                string
	ContextWindow        int64
	ReserveOutputTokens  int64
	AutoCompact          bool
	AutoCompactThreshold float64
}

// OrchestratorFromSession decodes OrchestratorSettings from session.Extensions.
// A missing or null entry returns the zero value with a nil error.
func OrchestratorFromSession(settings core.SessionSettings) (OrchestratorSettings, error) {
	if len(settings.Extensions) == 0 {
		return OrchestratorSettings{}, nil
	}
	raw, ok := settings.Extensions[OrchestratorSessionKey]
	if !ok {
		return OrchestratorSettings{}, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return OrchestratorSettings{}, nil
	}
	var out OrchestratorSettings
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		return OrchestratorSettings{}, fmt.Errorf("decode orchestrator session settings: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return OrchestratorSettings{}, errors.New("orchestrator settings require one JSON object")
	}
	return out, nil
}

// SetOrchestratorOnSession writes OrchestratorSettings into settings.Extensions.
// A zero value removes the key so empty sessions omit extension metadata.
func SetOrchestratorOnSession(settings *core.SessionSettings, orch OrchestratorSettings) error {
	if settings == nil {
		return errors.New("session settings pointer is required")
	}
	if !orch.Enabled && orch.Planning == (RoleModel{}) && orch.Execution == (RoleModel{}) && orch.Subagent == (RoleModel{}) && !orch.AutoExecute {
		if len(settings.Extensions) > 0 {
			delete(settings.Extensions, OrchestratorSessionKey)
			if len(settings.Extensions) == 0 {
				settings.Extensions = nil
			}
		}
		return nil
	}
	data, err := json.Marshal(orch)
	if err != nil {
		return fmt.Errorf("encode orchestrator session settings: %w", err)
	}
	if settings.Extensions == nil {
		settings.Extensions = make(map[string]json.RawMessage)
	}
	settings.Extensions[OrchestratorSessionKey] = json.RawMessage(data)
	return nil
}

// RoleBudgetSettings layers one role's budget overrides over the session
// settings. An explicit role window can only tighten the session limit.
func RoleBudgetSettings(settings core.SessionSettings, role RoleModel) core.SessionSettings {
	if role.ContextWindow != nil && (settings.ContextWindow == nil || *settings.ContextWindow <= 0 || *role.ContextWindow < *settings.ContextWindow) {
		settings.ContextWindow = role.ContextWindow
	}
	if role.AutoCompact != nil {
		settings.AutoCompact = role.AutoCompact
	}
	if role.AutoCompactThreshold != nil {
		settings.AutoCompactThreshold = role.AutoCompactThreshold
	}
	return settings
}

func validEffort(effort string) bool {
	switch effort {
	case "", model.ReasoningEffortNone, model.ReasoningEffortMinimal, model.ReasoningEffortLow,
		model.ReasoningEffortMedium, model.ReasoningEffortHigh, model.ReasoningEffortXHigh, model.ReasoningEffortMax:
		return true
	}
	return false
}

func validateRoleBudget(role RoleModel) error {
	if role.ContextWindow != nil && *role.ContextWindow <= 0 {
		return errors.New("Orchestrator role contextWindow must be positive")
	}
	if role.AutoCompactThreshold != nil && (math.IsNaN(*role.AutoCompactThreshold) || math.IsInf(*role.AutoCompactThreshold, 0) ||
		*role.AutoCompactThreshold <= 0 || *role.AutoCompactThreshold > 1) {
		return errors.New("Orchestrator role autoCompactThreshold must be greater than 0 and at most 1")
	}
	return nil
}

func resolveBudget(defaults core.ContextDefaults, settings core.SessionSettings, capacity int64) (ResolvedBudget, error) {
	window := defaults.WindowFor(capacity, settings.ContextWindow)
	effective := ResolvedBudget{
		ContextWindow:        window,
		ReserveOutputTokens:  defaults.ReserveOutputTokens,
		AutoCompact:          defaults.AutoCompact,
		AutoCompactThreshold: defaults.AutoCompactThreshold,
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
		effective.AutoCompactThreshold = core.DefaultAutoCompactThreshold
	}
	if effective.ContextWindow < 0 {
		return ResolvedBudget{}, errors.New("contextWindow must not be negative")
	}
	if effective.ReserveOutputTokens < 0 {
		return ResolvedBudget{}, errors.New("reserveOutputTokens must not be negative")
	}
	if effective.ContextWindow > 0 && effective.ReserveOutputTokens >= effective.ContextWindow {
		return ResolvedBudget{}, errors.New("reserveOutputTokens must be smaller than contextWindow")
	}
	if math.IsNaN(effective.AutoCompactThreshold) || math.IsInf(effective.AutoCompactThreshold, 0) ||
		effective.AutoCompactThreshold < 0 || effective.AutoCompactThreshold > 1 {
		return ResolvedBudget{}, errors.New("autoCompactThreshold must be between 0 and 1")
	}
	return effective, nil
}

// ValidateOrchestrator validates OrchestratorSettings against defaults and configured profiles.
func ValidateOrchestrator(orch OrchestratorSettings, settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) error {
	if !orch.Enabled {
		return nil
	}
	for _, role := range []RoleModel{orch.Planning, orch.Execution, orch.Subagent} {
		profile, ok := profiles[role.Profile]
		if !ok {
			return fmt.Errorf("unknown Orchestrator profile %q", role.Profile)
		}
		if !validEffort(role.Effort) {
			return fmt.Errorf("unsupported Orchestrator reasoning effort %q", role.Effort)
		}
		if err := validateRoleBudget(role); err != nil {
			return err
		}
		if _, err := resolveBudget(defaults, RoleBudgetSettings(settings, role), profile.ContextWindow); err != nil {
			return fmt.Errorf("Orchestrator role %q: %w", role.Profile, err)
		}
	}
	return nil
}

// SubagentBudget computes the effective context budget for the subagent role.
func SubagentBudget(orch OrchestratorSettings, settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) (ResolvedBudget, error) {
	sub, ok := profiles[orch.Subagent.Profile]
	if !ok {
		return ResolvedBudget{}, fmt.Errorf("unknown Orchestrator profile %q", orch.Subagent.Profile)
	}
	return resolveBudget(defaults, RoleBudgetSettings(settings, orch.Subagent), sub.ContextWindow)
}

// ResolveSubagentRole resolves the active subagent role configuration for a session.
func ResolveSubagentRole(settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) (ResolvedSubagentRole, bool, error) {
	orch, err := OrchestratorFromSession(settings)
	if err != nil || !orch.Enabled {
		return ResolvedSubagentRole{}, false, err
	}
	sub, ok := profiles[orch.Subagent.Profile]
	if !ok {
		return ResolvedSubagentRole{}, false, fmt.Errorf("unknown Orchestrator profile %q", orch.Subagent.Profile)
	}
	budget, err := resolveBudget(defaults, RoleBudgetSettings(settings, orch.Subagent), sub.ContextWindow)
	if err != nil {
		return ResolvedSubagentRole{}, false, fmt.Errorf("Orchestrator subagent budget: %w", err)
	}
	return ResolvedSubagentRole{
		Profile:              orch.Subagent.Profile,
		Effort:               orch.Subagent.Effort,
		Provider:             sub.Provider,
		Model:                sub.Model,
		ContextWindow:        budget.ContextWindow,
		ReserveOutputTokens:  budget.ReserveOutputTokens,
		AutoCompact:          budget.AutoCompact,
		AutoCompactThreshold: budget.AutoCompactThreshold,
	}, true, nil
}

// Settings owns orchestrator configuration and resolves model and context
// overrides after all per-turn extensions have selected the execution role.
func Settings() core.SettingsExtension {
	return core.SettingsExtension{Key: OrchestratorSessionKey, ValidateSession: validateSession, ResolveTurn: resolveTurn}
}

func validateSession(settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) error {
	orch, err := OrchestratorFromSession(settings)
	if err != nil {
		return err
	}
	return ValidateOrchestrator(orch, settings, defaults, profiles)
}

// resolveTurn applies the active Orchestrator lead role and its context
// budget overrides for the turn.
func resolveTurn(settings core.SessionSettings, intent core.TurnSettingsIntent, defaults core.ContextDefaults, profiles map[string]core.ModelOption) (core.ResolvedTurnSettings, error) {
	orch, err := OrchestratorFromSession(settings)
	if err != nil {
		return core.ResolvedTurnSettings{}, err
	}
	if !orch.Enabled {
		return core.ResolvedTurnSettings{SessionSettings: settings, Extensions: intent.Extensions}, nil
	}
	if strings.TrimSpace(intent.ModelOverride) != "" {
		return core.ResolvedTurnSettings{}, errors.New("model override conflicts with Orchestrator")
	}
	if err := ValidateOrchestrator(orch, settings, defaults, profiles); err != nil {
		return core.ResolvedTurnSettings{}, err
	}
	lead := orch.Lead(intent.ExecutionRole == "planning")
	settings.ModelProfile = lead.Profile
	settings.ReasoningEffort = lead.Effort
	settings.FastMode = false
	settings = RoleBudgetSettings(settings, lead)
	// Also verify the subagent role resolves cleanly before starting the turn.
	if _, err := SubagentBudget(orch, settings, defaults, profiles); err != nil {
		return core.ResolvedTurnSettings{}, fmt.Errorf("Orchestrator subagent budget: %w", err)
	}
	return core.ResolvedTurnSettings{SessionSettings: settings, EnforceContextBudget: true, Extensions: intent.Extensions}, nil
}

// MergeRoleChanges applies only fields changed in the picker. Enable/disable
// does not replace a workspace's model presets with those of an old session.
func MergeRoleChanges(current, before, after OrchestratorSettings) OrchestratorSettings {
	current.Enabled = after.Enabled
	if before.AutoExecute != after.AutoExecute {
		current.AutoExecute = after.AutoExecute
	}
	if (after.Enabled && current.Planning.Profile == "") || !reflect.DeepEqual(before.Planning, after.Planning) {
		current.Planning = after.Planning
	}
	if (after.Enabled && current.Execution.Profile == "") || !reflect.DeepEqual(before.Execution, after.Execution) {
		current.Execution = after.Execution
	}
	if (after.Enabled && current.Subagent.Profile == "") || !reflect.DeepEqual(before.Subagent, after.Subagent) {
		current.Subagent = after.Subagent
	}
	return current
}

// SelectModel deactivates roles without discarding the user's presets.
func SelectModel(s *core.SessionSettings, profile string) error {
	if profile == "" {
		return errors.New("model profile is required")
	}
	orch, err := OrchestratorFromSession(*s)
	if err != nil {
		return err
	}
	if orch.Enabled {
		orch.Enabled = false
		if err := SetOrchestratorOnSession(s, orch); err != nil {
			return err
		}
	}
	if s.ModelProfile != profile {
		s.FastMode = false
	}
	s.ModelProfile = profile
	return nil
}
