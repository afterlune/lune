package modelruntime

import (
	"errors"

	"github.com/afterlune/lune/app/internal/host/model"
)

// ProviderConfig selects a registered protocol independently from the provider name.
// Credentials are never included in logs or model profiles.
type ProviderConfig struct {
	Protocol         string                  `json:"protocol"`
	BaseURL          string                  `json:"baseURL"` // API root, or the full endpoint path for this protocol.
	APIKey           string                  `json:"apiKey"`
	ServerCompaction bool                    `json:"serverCompaction,omitempty"`
	ExtendedAudio    bool                    `json:"-"`
	Compaction       model.CompactionSupport `json:"-"`
	ContextScope     string                  `json:"-"`
}

// Config contains the model catalog settings consumed by ProviderCatalog.
type Config struct {
	Providers         map[string]ProviderConfig     `json:"providers"`
	Models            map[string]model.ModelProfile `json:"models"`
	DefaultModel      string                        `json:"defaultModel"`
	MaxParallelAgents int                           `json:"maxParallelAgents,omitempty"`
}

func (c Config) publicConfig() model.Config {
	providers := make(map[string]model.ProviderConfig, len(c.Providers))
	for name, p := range c.Providers {
		providers[name] = model.ProviderConfig{Protocol: p.Protocol, BaseURL: p.BaseURL, APIKey: p.APIKey, ServerCompaction: p.ServerCompaction}
	}
	return model.Config{Providers: providers, Profiles: c.Models, DefaultProfile: c.DefaultModel}
}

func (c Config) Validate() error {
	if c.MaxParallelAgents < 0 {
		return errors.New("maxParallelAgents must not be negative")
	}
	return c.publicConfig().ValidateStructure()
}

func (c Config) ValidateStructure() error {
	if c.MaxParallelAgents < 0 {
		return errors.New("maxParallelAgents must not be negative")
	}
	return c.publicConfig().ValidateStructure()
}

func (c Config) ParallelLimit() int {
	if c.MaxParallelAgents == 0 {
		return model.DefaultMaxParallelAgents
	}
	return c.MaxParallelAgents
}
