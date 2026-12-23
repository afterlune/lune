package tui

import (
	"context"

	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
)

func applySessionModelProfile(ctx context.Context, client *core.Core, sessionID, profile string) error {
	saved, err := client.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	settings := saved.Settings
	if settings.ModelProfile != profile {
		settings.FastMode = false
	}
	if orch, orchErr := subagent.OrchestratorFromSession(settings); orchErr == nil && orch.Enabled {
		orch.Enabled = false
		_ = subagent.SetOrchestratorOnSession(&settings, orch)
	}
	settings.ModelProfile = profile
	return client.SetSessionSettings(ctx, sessionID, settings)
}
