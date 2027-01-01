package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

func localBase(store *settings.Store, workspace string, diagnostics io.Writer, inspect bool) (settings.ResolvedProject, error) {
	shared, configured, err := store.EffectiveWebConfig(workspace)
	if err != nil {
		return settings.ResolvedProject{}, fmt.Errorf("load shared model settings: %w", err)
	}
	if configured {
		if !inspect {
			err = shared.RequireCredentials()
		}
		return shared, err
	}
	dir, err := settings.UserSettingsDirectory()
	if err != nil {
		return settings.ResolvedProject{}, err
	}
	path := filepath.Join(dir, "config.json")
	document, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return settings.ResolvedProject{ProjectConfig: core.DefaultProjectConfig()}, nil
	}
	if err != nil {
		return settings.ResolvedProject{}, fmt.Errorf("read user config: %w", err)
	}
	base, err := fileProject(path, document, systemProviderKeyring{}, diagnostics, inspect)
	if err != nil {
		return settings.ResolvedProject{}, fmt.Errorf("prepare user config %s: %w", path, err)
	}
	return base, nil
}

// The same catalog (including cached model IDs) is used when opening a local
// workspace, loading it in the service, and explaining a selection.
func (cat *terminalCatalog) project(ctx context.Context, diagnostics io.Writer) (core.ProjectConfig, bool, error) {
	project, ready, err := withTerminalAccounts(ctx, cat.manager, diagnostics, cat.base)
	if err == nil {
		cat.apply(&project.Models)
	}
	return project, ready, err
}

func printModelSource(workspace, id string, w io.Writer) error {
	store, err := settings.OpenUser()
	if err != nil {
		return fmt.Errorf("open settings database: %w", err)
	}
	defer store.Close()
	info, err := modelSource(context.Background(), store, modelauth.New(store), workspace, id)
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(info)
}

// Local diagnostics share the catalog used by the embedded runtime. Explicit
// session and role selections take precedence over the remembered draft.
func modelSource(ctx context.Context, store *settings.Store, accounts *modelauth.Manager, workspace, id string) (map[string]string, error) {
	base, err := localBase(store, workspace, nil, true)
	if err != nil {
		return nil, err
	}
	catalog := newTerminalCatalog(store, accounts, base.ProjectConfig)
	project, _, err := catalog.project(ctx, nil)
	if err != nil {
		return nil, err
	}
	last, err := store.LastSessionSettings(workspace)
	if err != nil {
		return nil, err
	}
	var profiles []core.ModelOption
	for key, p := range project.Models.Profiles {
		if !p.Unavailable {
			profiles = append(profiles, core.ModelOption{Profile: key})
		}
	}
	choice, notice := settings.ResolveDraft(last, profiles, project.Models.DefaultProfile)
	selection := "explicit"
	if id != "" {
		notice = ""
	}
	if id == "" {
		id, selection = choice.ModelProfile, "workspace"
		if id == "" {
			id, selection = project.Models.DefaultProfile, "project"
		}
	}
	effort := choice.ReasoningEffort
	mode := "single"
	if choice.Orchestrator.Enabled && selection != "explicit" {
		lead := choice.Orchestrator.Lead(false)
		mode, selection, id, effort = "orchestrator", "execution role", lead.Profile, lead.Effort
	}
	profile, ok := project.Models.Profiles[id]
	if !ok {
		return nil, errors.New("no matching model profile is configured")
	}
	provider, _ := settings.CatalogProvider(project.Models.Providers[profile.Provider])
	source, configured := base.Sources.Providers[profile.Provider]
	profileSource := base.Sources.Profiles[id]
	if !configured {
		source = settings.ProviderSource{Scope: "account", Credential: "account"}
		profileSource = "account"
	} else if profileSource == "" {
		profileSource = "model cache"
	}
	// Never serialize the provider or an entire URL: paths and queries may
	// contain credentials. Diagnostics only identify the service origin.
	origin := ""
	if u, err := url.Parse(provider.BaseURL); err == nil && u.Host != "" {
		origin = u.Scheme + "://" + u.Host
	}
	if source.Credential == "environment" && strings.TrimSpace(provider.APIKey) == "" {
		source.Credential = "missing environment variable"
	}
	return map[string]string{
		"mode": mode, "reasoningEffort": settings.StoredEffort(effort), "projectDefault": project.Models.DefaultProfile, "workspacePreference": last.ModelProfile, "selection": selection, "notice": notice,
		"profile": id, "profileSource": profileSource, "provider": profile.Provider, "providerSource": source.Scope,
		"model": profile.Model, "protocol": provider.Protocol, "origin": origin, "credentialSource": source.Credential,
	}, nil
}

func withTerminalAccounts(ctx context.Context, manager *modelauth.Manager, diagnostics io.Writer, project core.ProjectConfig) (core.ProjectConfig, bool, error) {
	project.Models.Providers = maps.Clone(project.Models.Providers)
	project.Models.Profiles = maps.Clone(project.Models.Profiles)
	configured := terminalDefault(&project.Models)
	accounts, err := manager.Accounts(ctx)
	if err != nil && diagnostics == nil {
		return project, false, err
	}
	if err != nil && diagnostics != nil {
		fmt.Fprintln(diagnostics, "Some saved model connections could not be opened. Use /login to connect again.")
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
	_, ready := settings.CatalogProvider(provider)
	return ready
}
