package model

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

// NewProviderCatalogWithHostProviders binds protocol factories and explicit providers.
func NewProviderCatalogWithHostProviders(config Config, overrides map[string]publicmodel.Provider, adapters []publicmodel.ProtocolAdapter) (*ProviderCatalog, error) {
	registry := make(map[string]publicmodel.ProtocolAdapter, len(adapters))
	for _, adapter := range adapters {
		if adapter.Protocol == "" || strings.TrimSpace(adapter.Protocol) != adapter.Protocol || adapter.NewProvider == nil {
			return nil, errors.New("protocol adapter requires a valid name and factory")
		}
		if _, duplicate := registry[adapter.Protocol]; duplicate {
			return nil, fmt.Errorf("duplicate model protocol adapter %q", adapter.Protocol)
		}
		registry[adapter.Protocol] = adapter
	}
	config.Providers = maps.Clone(config.Providers)
	config.Models = maps.Clone(config.Models)
	if config.Providers == nil {
		config.Providers = make(map[string]ProviderConfig)
	}
	for name, provider := range overrides {
		if provider == nil || provider.Name() != name {
			return nil, fmt.Errorf("provider override for %q has an invalid name", name)
		}
		if _, exists := config.Providers[name]; !exists {
			config.Providers[name] = ProviderConfig{}
		}
	}
	if err := config.ValidateStructure(); err != nil {
		return nil, err
	}
	catalog := &ProviderCatalog{config: config, providers: make(map[string]Provider, len(config.Providers))}
	for name, settings := range config.Providers {
		supplied, hasOverride := overrides[name]
		if hasOverride {
			var caps publicmodel.ProtocolCapabilities
			if described, ok := supplied.(publicmodel.ProtocolCapabilityProvider); ok {
				caps = described.ProtocolCapabilities()
			}
			if caps.ServerCompaction {
				if _, ok := supplied.(publicmodel.CompactionProvider); !ok {
					return nil, fmt.Errorf("provider %q declares server compaction but does not implement CompactionProvider", name)
				}
			}
			if err := config.publicConfig().ValidateProtocol(name, caps); err != nil {
				return nil, err
			}
			settings.ExtendedAudio = caps.ExtendedAudio
			config.Providers[name] = settings
			catalog.providers[name] = hostProvider{inner: supplied}
			continue
		}
		if settings.Protocol == "" {
			return nil, fmt.Errorf("provider %q requires a protocol adapter registration", name)
		}
		adapter, registered := registry[settings.Protocol]
		if !registered {
			return nil, fmt.Errorf("provider %q requires a registered adapter for protocol %q", name, settings.Protocol)
		}
		if settings.BaseURL == "" {
			settings.BaseURL = adapter.DefaultBaseURL
			config.Providers[name] = settings
		}
		if err := config.publicConfig().ValidateStructure(); err != nil {
			return nil, err
		}
		if err := config.publicConfig().ValidateProtocol(name, adapter.Capabilities); err != nil {
			return nil, err
		}
		settings.ExtendedAudio = adapter.Capabilities.ExtendedAudio
		if adapter.Capabilities.CredentialScopedContext {
			settings.ContextScope = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimSpace(settings.APIKey))))
		}
		config.Providers[name] = settings
		provider, err := adapter.NewProvider(name, config.publicConfig().Providers[name])
		if err != nil {
			return nil, fmt.Errorf("initialize provider %q: %w", name, err)
		}
		if provider == nil || provider.Name() != name {
			return nil, fmt.Errorf("protocol factory returned an invalid provider for %q", name)
		}
		if adapter.Capabilities.ServerCompaction {
			if _, ok := provider.(publicmodel.CompactionProvider); !ok {
				return nil, fmt.Errorf("protocol adapter %q declares server compaction but provider %q does not implement CompactionProvider", settings.Protocol, name)
			}
		}
		// A protocol may support remote compaction on only some endpoints.
		if endpoint, ok := provider.(publicmodel.ProtocolCapabilityProvider); ok && settings.ServerCompaction && !endpoint.ProtocolCapabilities().ServerCompaction {
			settings.LocalCompactionOnly = true
			config.Providers[name] = settings
		}
		catalog.providers[name] = hostProvider{inner: provider}
	}
	catalog.config = config
	return catalog, nil
}

// hostProvider keeps mutable runtime values isolated from host implementations.
// The shared DTOs need no conversion, but JSON copying also omits TranscriptOnly.
type hostProvider struct{ inner publicmodel.Provider }

func (p hostProvider) Name() string { return p.inner.Name() }

func (p hostProvider) SupportsFastMode(profile ModelProfile) bool {
	capability, ok := p.inner.(publicmodel.FastModeProvider)
	return ok && capability.SupportsFastMode(profile)
}

func (p hostProvider) PromptCacheCapabilities(profile ModelProfile) publicmodel.PromptCacheCapabilities {
	capability, ok := p.inner.(publicmodel.PromptCacheProvider)
	if !ok {
		return publicmodel.PromptCacheCapabilities{}
	}
	return capability.PromptCacheCapabilities(profile)
}

func (p hostProvider) filterFastMode(request ModelRequest, profile ModelProfile) ModelRequest {
	if request.FastMode {
		if request.Model != "" && request.Model != profile.Model {
			profile.Model = request.Model
			profile.FastServiceTier = ""
		}
		request.FastMode = p.SupportsFastMode(profile)
	}
	return request
}

func (p hostProvider) CreateResponse(ctx context.Context, request ModelRequest, profile ModelProfile) (*ModelResponse, error) {
	hostRequest, err := cloneModelRequestForHost(p.filterFastMode(request, profile))
	if err != nil {
		return nil, fmt.Errorf("copy request for host provider: %w", err)
	}
	response, err := p.inner.CreateResponse(ctx, hostRequest, profile)
	if response == nil {
		return nil, err
	}
	requestErr := err
	responseCopy, err := cloneForHost(response)
	if err != nil {
		return nil, fmt.Errorf("copy response from host provider: %w", err)
	}
	if response.ProviderContext != nil {
		native := *response.ProviderContext
		native.Payload = cloneJSON(native.Payload)
		responseCopy.ProviderContext = &native
	}
	responseCopy.PromptCacheTurnState = response.PromptCacheTurnState
	return responseCopy, requestErr
}

func (p hostProvider) CompactResponse(ctx context.Context, request ModelRequest, profile ModelProfile) (*ModelResponse, error) {
	provider, ok := p.inner.(publicmodel.CompactionProvider)
	if !ok {
		return nil, publicmodel.ErrCompactionUnsupported
	}
	hostRequest, err := cloneModelRequestForHost(request)
	if err != nil {
		return nil, fmt.Errorf("copy request for host provider compaction: %w", err)
	}
	response, err := provider.CompactResponse(ctx, hostRequest, profile)
	if response == nil {
		return nil, err
	}
	responseCopy, copyErr := cloneForHost(response)
	if copyErr != nil {
		return nil, fmt.Errorf("copy compacted response from host provider: %w", copyErr)
	}
	return responseCopy, err
}

func (p hostProvider) StreamResponse(ctx context.Context, request ModelRequest, profile ModelProfile, emit func(ModelStreamEvent) error) (*ModelResponse, error) {
	hostRequest, err := cloneModelRequestForHost(p.filterFastMode(request, profile))
	if err != nil {
		return nil, fmt.Errorf("copy request for host provider: %w", err)
	}
	response, err := p.inner.StreamResponse(ctx, hostRequest, profile, func(event publicmodel.ModelStreamEvent) error {
		if emit == nil {
			return nil
		}
		copiedEvent, err := cloneForHost(event)
		if err != nil {
			return fmt.Errorf("copy event from host provider: %w", err)
		}
		return emit(copiedEvent)
	})
	if response == nil {
		return nil, err
	}
	requestErr := err
	responseCopy, err := cloneForHost(response)
	if err != nil {
		return nil, fmt.Errorf("copy response from host provider: %w", err)
	}
	if response.ProviderContext != nil {
		native := *response.ProviderContext
		native.Payload = cloneJSON(native.Payload)
		responseCopy.ProviderContext = &native
	}
	responseCopy.PromptCacheTurnState = response.PromptCacheTurnState
	return responseCopy, requestErr
}

func cloneModelRequestForHost(request ModelRequest) (publicmodel.ModelRequest, error) {
	hostRequest, err := cloneForHost(request)
	if err != nil {
		return hostRequest, err
	}
	if request.PromptCache != nil {
		hint := *request.PromptCache
		hostRequest.PromptCache = &hint
	}
	hostRequest.FastMode = request.FastMode
	return hostRequest, nil
}

func cloneForHost[T any](value T) (T, error) {
	var copy T
	data, err := json.Marshal(value)
	if err != nil {
		return copy, err
	}
	if len(data) == 0 || string(data) == "null" {
		return copy, errors.New("empty model payload")
	}
	if err := json.Unmarshal(data, &copy); err != nil {
		return copy, err
	}
	return copy, nil
}
