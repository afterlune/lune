package model

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	// These wire-format names are identifiers for serialized configuration.
	// Protocol adapters declare the registrations and capabilities for them.
	ProtocolResponses         = "responses"
	ProtocolAnthropicMessages = "anthropic-messages"
	ProtocolChatCompletions   = "chat-completions"
	// DefaultMaxParallelAgents is the default limit for concurrent agents.
	DefaultMaxParallelAgents = 4
)

// ProviderConfig configures a registered protocol adapter. Credentials are kept
// in memory and are never included in model profiles or runtime events.
type ProviderConfig struct {
	// Protocol names a registered adapter unless Config.ModelProviders supplies
	// that provider directly; direct providers may leave it empty.
	Protocol         string `json:"protocol"`
	BaseURL          string `json:"baseURL"`
	APIKey           string `json:"apiKey"`
	ServerCompaction bool   `json:"serverCompaction,omitempty"`
}

// ModelProfile binds a stable profile name to a provider and model ID.
type ModelProfile struct {
	Provider            string `json:"provider"`
	Model               string `json:"model"`
	DisplayName         string `json:"displayName,omitempty"`
	ContextWindow       int64  `json:"contextWindow,omitempty"`
	MaxOutputTokens     int64  `json:"maxOutputTokens,omitempty"`
	SupportsInputImages bool   `json:"supportsInputImages,omitempty"`
	SupportsInputAudio  bool   `json:"supportsInputAudio,omitempty"`
	SupportsInputVideo  bool   `json:"supportsInputVideo,omitempty"`
	// CatalogOrder is the one-based supplier position, zero for manual entries.
	CatalogOrder int `json:"-"`
	// Unavailable preserves a removed default's identity without offering it for selection.
	Unavailable bool `json:"-"`
	// FastServiceTier is host-supplied catalog metadata for authenticated accounts.
	FastServiceTier string `json:"-"`
}

// EffectiveDisplayName returns the friendly display name, falling back to Model.
func (p ModelProfile) EffectiveDisplayName() string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.Model
}

// Config is the model catalog nested under ProjectConfig.models.
type Config struct {
	Providers      map[string]ProviderConfig `json:"providers"`
	Profiles       map[string]ModelProfile   `json:"profiles"`
	DefaultProfile string                    `json:"defaultProfile"`
}

// Validate checks protocol-independent catalog structure. Protocol-specific
// capabilities and settings are checked when a runtime binds its registrations.
func (c Config) Validate() error {
	return c.ValidateStructure()
}

// ValidateStructure checks catalog references and common values before host
// protocol factories resolve defaults and validate protocol-specific settings.
func (c Config) ValidateStructure() error {
	if len(c.Providers) == 0 || len(c.Profiles) == 0 {
		return errors.New("at least one provider and model profile must be configured")
	}
	if strings.TrimSpace(c.DefaultProfile) == "" {
		return errors.New("defaultProfile is required")
	}
	if _, ok := c.Profiles[c.DefaultProfile]; !ok {
		return fmt.Errorf("defaultProfile %q does not name a configured model profile", c.DefaultProfile)
	}
	for name, provider := range c.Providers {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return errors.New("provider names must be non-empty and unpadded")
		}
		if strings.TrimSpace(provider.Protocol) != provider.Protocol {
			return fmt.Errorf("provider %q has a padded protocol", name)
		}
		if provider.BaseURL != "" {
			if err := validateBaseURL(provider.BaseURL); err != nil {
				return fmt.Errorf("provider %q: %w", name, err)
			}
		}
	}
	for name, profile := range c.Profiles {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return errors.New("model profile names must be non-empty and unpadded")
		}
		if strings.TrimSpace(profile.Model) == "" {
			return fmt.Errorf("model profile %q requires a model ID", name)
		}
		_, ok := c.Providers[profile.Provider]
		if !ok {
			return fmt.Errorf("model profile %q references unconfigured provider %q", name, profile.Provider)
		}
		if profile.MaxOutputTokens < 0 {
			return fmt.Errorf("model profile %q maxOutputTokens must not be negative", name)
		}
		if profile.ContextWindow < 0 {
			return fmt.Errorf("model profile %q contextWindow must not be negative", name)
		}
	}
	return nil
}

// ValidateProtocol checks the requested features against one bound protocol.
func (c Config) ValidateProtocol(providerName string, caps ProtocolCapabilities) error {
	provider := c.Providers[providerName]
	if provider.ServerCompaction && !caps.Compaction.Available() {
		return fmt.Errorf("provider %q enables serverCompaction but its bound provider does not support server compaction", providerName)
	}
	for name, profile := range c.Profiles {
		if profile.Provider != providerName {
			continue
		}
		if profile.SupportsInputVideo && !caps.InputVideo {
			return fmt.Errorf("model profile %q enables supportsInputVideo but protocol %q does not support video input", name, provider.Protocol)
		}
		if profile.SupportsInputAudio && !caps.InputAudio {
			return fmt.Errorf("model profile %q enables supportsInputAudio but protocol %q does not support audio input", name, provider.Protocol)
		}
		if caps.RequiresMaxOutputTokens && profile.MaxOutputTokens == 0 {
			return fmt.Errorf("model profile %q using %s requires maxOutputTokens", name, provider.Protocol)
		}
	}
	return nil
}

func validateBaseURL(value string) error {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return errors.New("baseURL must be an http or https URL without query or fragment")
	}
	if strings.TrimSpace(value) != value {
		return errors.New("baseURL must not contain surrounding whitespace")
	}
	return nil
}
