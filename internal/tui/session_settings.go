package tui

import (
	"context"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/ext/team"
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
	if orch, orchErr := team.OrchestratorFromSession(settings); orchErr == nil && orch.Enabled {
		orch.Enabled = false
		_ = team.SetOrchestratorOnSession(&settings, orch)
	}
	settings.ModelProfile = profile
	return client.SetSessionSettings(ctx, sessionID, settings)
}
