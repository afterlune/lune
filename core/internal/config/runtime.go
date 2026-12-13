package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	publicmodel "github.com/afterlune/lune/core/model"
)

// LoadForRuntime selects the project config.json or a host-supplied project
// config, then overlays explicit host model settings.
func LoadForRuntime(workspace string, supplied *publicmodel.Config, hostProviders map[string]publicmodel.Provider, projectConfig *ProjectConfig, maxParallelAgents int) (Config, error) {
	return loadForRuntime(workspace, supplied, hostProviders, projectConfig, maxParallelAgents, true, false)
}

// LoadRegistered loads project settings before the runtime binds registered protocols.
func LoadRegistered(workspace string, supplied *publicmodel.Config, hostProviders map[string]publicmodel.Provider, projectConfig *ProjectConfig, maxParallelAgents int, legacyMCP bool) (Config, error) {
	return loadForRuntime(workspace, supplied, hostProviders, projectConfig, maxParallelAgents, legacyMCP, true)
}

func loadForRuntime(workspace string, supplied *publicmodel.Config, hostProviders map[string]publicmodel.Provider, projectConfig *ProjectConfig, maxParallelAgents int, legacyMCP, registeredProtocols bool) (Config, error) {
	var loaded Config
	if projectConfig != nil {
		loaded = projectConfig.toConfig()
		loaded.Models.Providers = maps.Clone(loaded.Models.Providers)
		loaded.Models.Profiles = maps.Clone(loaded.Models.Profiles)
		loaded.MCPServers = CloneMCPServers(loaded.MCPServers)
		loaded.applyDefaults()
	} else if workspace == "" {
		if supplied == nil {
			return Config{}, errors.New("project config or model config is required when workspace is empty")
		}
		loaded = DefaultEmbeddedProjectConfig().toConfig()
		if legacyMCP {
			loaded = DefaultProjectConfig().toConfig()
		}
	} else {
		validateProjectModelCatalog := !registeredProtocols && supplied == nil && len(hostProviders) == 0
		fileConfig, err := load(filepath.Join(workspace, FileName), validateProjectModelCatalog, legacyMCP)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) || supplied == nil {
				return Config{}, err
			}
			loaded = DefaultEmbeddedProjectConfig().toConfig()
			if legacyMCP {
				loaded = DefaultProjectConfig().toConfig()
			}
		} else {
			loaded = fileConfig
		}
	}
	if !legacyMCP {
		loaded.MCPServers = nil
	}
	if supplied != nil {
		if loaded.Models.Providers == nil {
			loaded.Models.Providers = make(map[string]publicmodel.ProviderConfig, len(supplied.Providers))
		}
		for name, provider := range supplied.Providers {
			loaded.Models.Providers[name] = publicmodel.ProviderConfig{
				Protocol: provider.Protocol, BaseURL: provider.BaseURL, APIKey: provider.APIKey,
				ServerCompaction: provider.ServerCompaction,
			}
		}
		if loaded.Models.Profiles == nil {
			loaded.Models.Profiles = make(map[string]publicmodel.ModelProfile, len(supplied.Profiles))
		}
		for name, profile := range supplied.Profiles {
			loaded.Models.Profiles[name] = profile
		}
		if supplied.DefaultProfile != "" {
			loaded.Models.DefaultProfile = supplied.DefaultProfile
		}
	}
	if maxParallelAgents > 0 {
		loaded.Runtime.MaxParallelAgents = maxParallelAgents
	}
	if loaded.Models.Providers == nil {
		loaded.Models.Providers = make(map[string]publicmodel.ProviderConfig)
	}
	for name, provider := range hostProviders {
		if provider == nil || name == "" || provider.Name() != name {
			return Config{}, fmt.Errorf("host model provider %q has an invalid name", name)
		}
		if _, ok := loaded.Models.Providers[name]; !ok {
			loaded.Models.Providers[name] = publicmodel.ProviderConfig{}
		}
	}
	loaded.applyDefaults()
	validate := loaded.Validate
	if registeredProtocols {
		validate = func() error {
			if err := loaded.ModelConfig().ValidateStructure(); err != nil {
				return err
			}
			return loaded.validateRuntimeSettings()
		}
	}
	if err := validate(); err != nil {
		return Config{}, fmt.Errorf("validate runtime configuration: %w", err)
	}
	return loaded, nil
}
