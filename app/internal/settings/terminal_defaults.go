package settings

import (
	"context"
	"strings"

	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
)

const DefaultReasoningEffort = "max"

type sessionSettingsClient interface {
	ListModelProfiles() []core.ModelOption
	GetSession(context.Context, string) (core.Session, error)
	SetSessionSettings(context.Context, string, core.SessionSettings) error
}

// ApplyTerminalDefaults stores a reasoning default only when the user has not set one.
func ApplyTerminalDefaults(ctx context.Context, client sessionSettingsClient, sessionID string) error {
	if client == nil || sessionID == "" {
		return nil
	}
	saved, err := client.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if saved.Settings.ReasoningEffort != "" {
		return nil
	}
	// A removed profile must remain inspectable so the user can replace it.
	if id := saved.Settings.ModelProfile; id != "" {
		if _, ok := FindProfile(client.ListModelProfiles(), id); !ok {
			return nil
		}
	}
	settings := saved.Settings
	settings.ReasoningEffort = DefaultReasoningEffort
	return client.SetSessionSettings(ctx, sessionID, settings)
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
	saved, err := client.GetSession(ctx, sessionID)
	if err != nil {
		return core.SessionSettings{}, err
	}
	next := saved.Settings
	if next.ModelProfile != profile {
		next.FastMode = false
	}
	orch, err := subagent.OrchestratorFromSession(next)
	if err != nil {
		return core.SessionSettings{}, err
	}
	if orch.Enabled {
		orch.Enabled = false
		if err := subagent.SetOrchestratorOnSession(&next, orch); err != nil {
			return core.SessionSettings{}, err
		}
	}
	next.ModelProfile = profile
	return next, client.SetSessionSettings(ctx, sessionID, next)
}
