package modelruntime

import (
	"context"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
)

type ProviderCatalog struct {
	config    Config
	providers map[string]model.Provider
}

func (c *ProviderCatalog) DefaultModel() string {
	if c == nil {
		return ""
	}
	return c.config.DefaultModel
}

func (c *ProviderCatalog) ParallelLimit() int {
	if c == nil {
		return model.DefaultMaxParallelAgents
	}
	return c.config.ParallelLimit()
}

func (c *ProviderCatalog) Profile(name string) (model.ModelProfile, bool) {
	if c == nil {
		return model.ModelProfile{}, false
	}
	profile, ok := c.config.Models[name]
	return profile, ok
}

// ProviderConfig returns the API protocol and endpoint capabilities selected
// for one configured provider.
func (c *ProviderCatalog) ProviderConfig(name string) (ProviderConfig, bool) {
	if c == nil {
		return ProviderConfig{}, false
	}
	provider, ok := c.config.Providers[name]
	return provider, ok
}

func (c *ProviderCatalog) Profiles() map[string]model.ModelProfile {
	profiles := make(map[string]model.ModelProfile)
	if c == nil {
		return profiles
	}
	for name, profile := range c.config.Models {
		if !profile.Unavailable {
			profiles[name] = profile
		}
	}
	return profiles
}

func (c *ProviderCatalog) SupportsFastMode(profile model.ModelProfile) bool {
	provider, ok := c.providers[profile.Provider].(model.FastModeProvider)
	return ok && provider.SupportsFastMode(profile)
}

func (c *ProviderCatalog) NewClient(profileID string) (*Client, error) {
	if c == nil {
		return nil, errors.New("model provider catalog is nil")
	}
	profile, ok := c.config.Models[profileID]
	if !ok {
		return nil, fmt.Errorf("unknown model profile %q", profileID)
	}
	provider, ok := c.providers[profile.Provider]
	if !ok {
		return nil, fmt.Errorf("provider %q is unavailable for model profile %q", profile.Provider, profileID)
	}
	return &Client{extendedAudio: c.config.Providers[profile.Provider].ExtendedAudio,
		provider: provider, profileID: profileID, profile: profile,
	}, nil
}

func (c *Client) ProfileID() string {
	if c == nil {
		return ""
	}
	return c.profileID
}

func (c *Client) ProviderName() string {
	if c == nil || c.provider == nil {
		return ""
	}
	return c.provider.Name()
}

func (c *Client) ModelName() string {
	if c == nil {
		return ""
	}
	return c.profile.Model
}

// Preconnect is a best-effort transport handshake, never a model call.
func (c *ProviderCatalog) Preconnect(ctx context.Context, profile model.ModelProfile, hint model.PromptCacheHint) {
	if c == nil || profile.Unavailable {
		return
	}
	if provider, ok := c.providers[profile.Provider].(preconnector); ok {
		provider.Preconnect(ctx, hint)
	}
}
