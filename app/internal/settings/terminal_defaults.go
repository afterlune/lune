package settings

import (
	"context"
	"strings"

	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
)

const DefaultReasoningEffort = "max"

type sessionSettingsClient interface {
	ModifySessionSettings(context.Context, string, func(*core.SessionSettings) error) (core.SessionSettings, error)
}

// FindProfile resolves an exact profile ID first. Model names alone cannot
// identify a provider or account, so stored preferences never use them.
func FindProfile(profiles []core.ModelOption, id string) (core.ModelOption, bool) {
	for _, p := range profiles {
		if p.Profile == id {
			return p, true
		}
	}
	for _, p := range profiles {
		if strings.EqualFold(p.Profile, id) {
			return p, true
		}
	}
	return core.ModelOption{}, false
}

// FindModelChoice also accepts the model name typed in /model.
func FindModelChoice(profiles []core.ModelOption, name string) (core.ModelOption, bool) {
	if p, ok := FindProfile(profiles, name); ok {
		return p, true
	}
	for _, p := range profiles {
		if strings.EqualFold(p.Model, name) {
			return p, true
		}
	}
	return core.ModelOption{}, false
}

// ApplyModelProfile selects a single model without discarding role presets.
func ApplyModelProfile(ctx context.Context, client sessionSettingsClient, sessionID, profile string) (core.SessionSettings, error) {
	return client.ModifySessionSettings(ctx, sessionID, func(s *core.SessionSettings) error {
		return subagent.SelectModel(s, profile)
	})
}

// ApplyModelAndBudget atomically updates the selected model and context/output/compaction overrides.
func ApplyModelAndBudget(ctx context.Context, client sessionSettingsClient, sessionID, profile string, contextWindow, maxOutputTokens *int64, autoCompact *bool, autoCompactThreshold *float64) (core.SessionSettings, error) {
	return client.ModifySessionSettings(ctx, sessionID, func(s *core.SessionSettings) error {
		if err := subagent.SelectModel(s, profile); err != nil {
			return err
		}
		s.ContextWindow = cloneInt64Ptr(contextWindow)
		s.MaxOutputTokens = cloneInt64Ptr(maxOutputTokens)
		s.AutoCompact = cloneBoolPtr(autoCompact)
		s.AutoCompactThreshold = cloneFloat64Ptr(autoCompactThreshold)
		return nil
	})
}
