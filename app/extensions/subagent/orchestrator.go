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
// for that role. Empty effort uses the provider default; automatic model limits
// follow the role profile. Compression and output reserve inherit session policy.
type RoleModel struct {
	MaxOutputTokens      *int64   `json:"max_output_tokens,omitempty"`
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

// ResolvedSubagentRole carries the resolved profile, effort, and budget for subagents.
type ResolvedSubagentRole struct {
	MaxOutputTokens      int64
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

// RoleBudgetSettings separates model-specific choices from session policy.
func RoleBudgetSettings(settings core.SessionSettings, role RoleModel) core.SessionSettings {
	settings.ContextWindow = role.ContextWindow
	settings.MaxOutputTokens = role.MaxOutputTokens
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
	if role.MaxOutputTokens != nil && *role.MaxOutputTokens <= 0 {
		return errors.New("role maxOutputTokens must be positive")
	}
	if role.ContextWindow != nil && *role.ContextWindow <= 0 {
		return errors.New("Orchestrator role contextWindow must be positive")
	}
	if role.AutoCompactThreshold != nil && (math.IsNaN(*role.AutoCompactThreshold) || math.IsInf(*role.AutoCompactThreshold, 0) ||
		*role.AutoCompactThreshold <= 0 || *role.AutoCompactThreshold > 1) {
		return errors.New("Orchestrator role autoCompactThreshold must be greater than 0 and at most 1")
	}
	return nil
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
		if _, err := defaults.Resolve(RoleBudgetSettings(settings, role), profile); err != nil {
			return fmt.Errorf("Orchestrator role %q: %w", role.Profile, err)
		}
	}
	return nil
}

// SubagentBudget computes the effective context budget for the subagent role.
func SubagentBudget(orch OrchestratorSettings, settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) (core.ContextDefaults, error) {
	sub, ok := profiles[orch.Subagent.Profile]
	if !ok {
		return core.ContextDefaults{}, fmt.Errorf("unknown Orchestrator profile %q", orch.Subagent.Profile)
	}
	return defaults.Resolve(RoleBudgetSettings(settings, orch.Subagent), sub)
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
	budget, err := defaults.Resolve(RoleBudgetSettings(settings, orch.Subagent), sub)
	if err != nil {
		return ResolvedSubagentRole{}, false, fmt.Errorf("Orchestrator subagent budget: %w", err)
	}
	return ResolvedSubagentRole{
		Profile:         orch.Subagent.Profile,
		Effort:          orch.Subagent.Effort,
		Provider:        sub.Provider,
		Model:           sub.Model,
		MaxOutputTokens: budget.MaxOutputTokens, ContextWindow: budget.ContextWindow,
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
