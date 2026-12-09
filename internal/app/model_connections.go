package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/internal/modelauth"
)

func terminalModelConfig(ctx context.Context, manager *modelauth.Manager, diagnostics io.Writer) (core.ProjectConfig, bool, error) {
	project, path, err := loadUserProjectConfigWithDiagnostics(diagnostics)
	switch {
	case errors.Is(err, os.ErrNotExist):
		project = unconfiguredTerminalProject()
	case err != nil:
		// A valid local document with an intentionally empty model catalog can
		// still provide runtime settings for the models connected in the TUI.
		raw, readErr := os.ReadFile(path)
		empty := unconfiguredTerminalProject()
		if readErr != nil || json.Unmarshal(raw, &empty) != nil ||
			len(empty.Models.Providers) > 0 || len(empty.Models.Profiles) > 0 || empty.Models.DefaultProfile != "" {
			return project, false, err
		}
		project = empty
	}

	configured := terminalDefault(&project.Models)
	accounts, err := manager.Accounts(ctx)
	if err != nil && diagnostics != nil {
		fmt.Fprintln(diagnostics, "Some saved model connections could not be opened. Use /login to connect again.")
	}
	catalogCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for i := range accounts {
		accounts[i] = manager.RefreshSpeedCatalog(catalogCtx, accounts[i])
	}
	manager.Apply(&project.Models, accounts, configured)
	return project, configured || slices.ContainsFunc(accounts, func(a modelauth.Account) bool { return a.Connected }), nil
}

func terminalDefault(catalog *model.Config) bool {
	if profileConfigured(catalog, catalog.DefaultProfile) {
		return true
	}
	var profiles []string
	for id := range catalog.Profiles {
		if profileConfigured(catalog, id) {
			profiles = append(profiles, id)
		}
	}
	slices.Sort(profiles)
	if len(profiles) == 0 {
		return false
	}
	catalog.DefaultProfile = profiles[0]
	return true
}

func profileConfigured(catalog *model.Config, id string) bool {
	profile, ok := catalog.Profiles[id]
	if !ok {
		return false
	}
	provider, ok := catalog.Providers[profile.Provider]
	if !ok {
		return false
	}
	if strings.TrimSpace(provider.APIKey) != "" {
		return true
	}
	// These shipped presets require credentials. Keyless custom endpoints
	// continue to work as configured.
	switch strings.TrimRight(provider.BaseURL, "/") {
	case "https://api.openai.com/v1", "https://api.anthropic.com", "https://api.deepseek.com":
		return false
	default:
		return true
	}
}

func unconfiguredTerminalProject() core.ProjectConfig {
	project := core.DefaultProjectConfig()
	project.MCPServers = nil
	return project
}
