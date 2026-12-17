package model

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	publicmodel "github.com/afterlune/lune/core/model"
)

// Provider is the network boundary for one model API. Request/response values
// are the agent's shared conversation contract; implementations translate
// them to the provider's native wire format.
type Provider = publicmodel.Provider
type CompactionProvider = publicmodel.CompactionProvider

var ErrCompactionUnsupported = publicmodel.ErrCompactionUnsupported

type ModelStreamEventType = publicmodel.ModelStreamEventType

const (
	ModelStreamGenerationStarted = publicmodel.ModelStreamGenerationStarted
	ModelStreamTextDelta         = publicmodel.ModelStreamTextDelta
	ModelStreamReasoningDelta    = publicmodel.ModelStreamReasoningDelta
	ModelStreamToolStarted       = publicmodel.ModelStreamToolStarted
	ModelStreamToolCompleted     = publicmodel.ModelStreamToolCompleted
	ModelStreamToolDelta         = publicmodel.ModelStreamToolDelta
	ModelStreamCompleted         = publicmodel.ModelStreamCompleted
	ModelStreamFailed            = publicmodel.ModelStreamFailed
)

// ModelStreamEvent is the provider-neutral streaming surface consumed by
// Agent and Core.
type ModelStreamEvent = publicmodel.ModelStreamEvent
type UserQuestionOption = publicmodel.UserQuestionOption
type UserQuestionItem = publicmodel.UserQuestionItem
type UserQuestionResponse = publicmodel.UserQuestionResponse

type ProviderCatalog struct {
	config    Config
	providers map[string]Provider
}

type agentIDContextKey struct{}

func WithAgentID(ctx context.Context, agentID string) context.Context {
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, agentIDContextKey{}, agentID)
}

func AgentIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	value, _ := ctx.Value(agentIDContextKey{}).(string)
	return value
}

func (c *ProviderCatalog) DefaultModel() string {
	if c == nil {
		return ""
	}
	return c.config.DefaultModel
}

func (c *ProviderCatalog) ParallelLimit() int {
	if c == nil {
		return DefaultMaxParallelAgents
	}
	return c.config.ParallelLimit()
}

func (c *ProviderCatalog) Profile(name string) (ModelProfile, bool) {
	if c == nil {
		return ModelProfile{}, false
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

func (c *ProviderCatalog) Profiles() map[string]ModelProfile {
	profiles := make(map[string]ModelProfile)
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

func (c *ProviderCatalog) SupportsFastMode(profile ModelProfile) bool {
	provider, ok := c.providers[profile.Provider].(publicmodel.FastModeProvider)
	return ok && provider.SupportsFastMode(profile)
}

func (c *ProviderCatalog) NewClient(profileID string, tools ToolExecutor, logger *slog.Logger) (*Client, error) {
	if c == nil {
		return nil, errors.New("model provider catalog is nil")
	}
	if tools == nil {
		return nil, errors.New("tool executor is required")
	}
	profile, ok := c.config.Models[profileID]
	if !ok {
		return nil, fmt.Errorf("unknown model profile %q", profileID)
	}
	provider, ok := c.providers[profile.Provider]
	if !ok {
		return nil, fmt.Errorf("provider %q is unavailable for model profile %q", profile.Provider, profileID)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{provider: provider, profileID: profileID, profile: profile, tools: tools, logger: logger}, nil
}

// NewClientWithProvider constructs a Client bound to profileID's limits and
// metadata while dispatching requests through an explicit host provider.
func (c *ProviderCatalog) NewClientWithProvider(profileID string, provider publicmodel.Provider, tools ToolExecutor, logger *slog.Logger) (*Client, error) {
	if c == nil {
		return nil, errors.New("model provider catalog is nil")
	}
	if provider == nil {
		return nil, errors.New("provider is required")
	}
	if tools == nil {
		return nil, errors.New("tool executor is required")
	}
	profile, ok := c.config.Models[profileID]
	if !ok {
		return nil, fmt.Errorf("unknown model profile %q", profileID)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		provider:  hostProvider{inner: provider},
		profileID: profileID,
		profile:   profile,
		tools:     tools,
		logger:    logger,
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
