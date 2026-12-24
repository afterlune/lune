package config

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/afterlune/lune/app/internal/host/ext"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

// LoadForRuntime loads a host-supplied project config and overlays explicit
// host model settings. Core never discovers configuration files.
func LoadForRuntime(supplied *publicmodel.Config, hostProviders map[string]publicmodel.Provider, projectConfig *ProjectConfig, maxParallelAgents int, extensionValidators ...map[string]func(json.RawMessage) error) (Config, error) {
	var validators map[string]func(json.RawMessage) error
	if len(extensionValidators) > 0 {
		validators = extensionValidators[0]
	}
	return loadForRuntime(supplied, hostProviders, projectConfig, maxParallelAgents, validators, false)
}

// LoadRegistered loads project settings before the runtime binds registered protocols.
func LoadRegistered(supplied *publicmodel.Config, hostProviders map[string]publicmodel.Provider, projectConfig *ProjectConfig, maxParallelAgents int, extensionValidators map[string]func(json.RawMessage) error) (Config, error) {
	return loadForRuntime(supplied, hostProviders, projectConfig, maxParallelAgents, extensionValidators, true)
}

func loadForRuntime(supplied *publicmodel.Config, hostProviders map[string]publicmodel.Provider, projectConfig *ProjectConfig, maxParallelAgents int, extensionValidators map[string]func(json.RawMessage) error, registeredProtocols bool) (Config, error) {
	var loaded Config
	if projectConfig != nil {
		loaded = projectConfig.toConfig()
		loaded.Models.Providers = maps.Clone(loaded.Models.Providers)
		loaded.Models.Profiles = maps.Clone(loaded.Models.Profiles)
		loaded.Extensions = CloneExtensions(loaded.Extensions)
		loaded.applyDefaults()
	} else {
		loaded = DefaultProjectConfig().toConfig()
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
		if ext.IsNil(provider) || name == "" || provider.Name() != name {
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
	if err := ValidateExtensions(loaded.Extensions, extensionValidators); err != nil {
		return Config{}, fmt.Errorf("validate runtime configuration: %w", err)
	}
	return loaded, nil
}
