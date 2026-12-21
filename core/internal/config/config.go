// Package config loads and validates the workspace's project configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"

	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
)

const (
	FileName = "config.json"
	// DefaultAutoCompactThreshold is used when auto compaction is enabled and no threshold is configured.
	DefaultAutoCompactThreshold          = 0.8
	DefaultAttachmentMaxFiles            = 5
	DefaultAttachmentMaxFileBytes  int64 = 10 << 20
	DefaultAttachmentMaxTotalBytes int64 = 20 << 20
)

// RuntimeConfig contains kernel task defaults and execution limits.
type RuntimeConfig struct {
	Permissions struct {
		Normal string `json:"normal,omitempty"`
		Plan   string `json:"plan,omitempty"`
	} `json:"permissions,omitzero"`
	MaxParallelAgents    int     `json:"maxParallelAgents,omitempty"`
	ContextWindow        int64   `json:"contextWindow,omitempty"`
	AutoCompact          bool    `json:"autoCompact"`
	AutoCompactThreshold float64 `json:"autoCompactThreshold,omitempty"`
	ReserveOutputTokens  int64   `json:"reserveOutputTokens,omitempty"`
}

// ProjectConfig is the canonical config.json and host-supplied project shape.
type ProjectConfig struct {
	Models      publicmodel.Config `json:"models"`
	Runtime     RuntimeConfig      `json:"runtime"`
	Attachments AttachmentLimits   `json:"attachments,omitempty"`
	// Extensions stores opaque JSON configuration sections owned by external
	// extensions (for example "mcp", "coding", "team"). Core never parses these
	// schemas; any non-null section present at startup or reload without a
	// registered validator fails explicitly.
	Extensions map[string]json.RawMessage `json:"extensions,omitempty"`
}

// Config is the validated runtime form of ProjectConfig.
type Config struct {
	ProjectConfig
}

// DefaultProjectConfig returns kernel defaults used by config.json.
func DefaultProjectConfig() ProjectConfig {
	return ProjectConfig{
		Models: publicmodel.Config{
			Providers: map[string]publicmodel.ProviderConfig{},
			Profiles:  map[string]publicmodel.ModelProfile{},
		},
		Runtime: RuntimeConfig{AutoCompact: true, AutoCompactThreshold: DefaultAutoCompactThreshold},
	}
}

// CloneExtensions returns a deep copy of an extension configuration map.
func CloneExtensions(extensions map[string]json.RawMessage) map[string]json.RawMessage {
	if len(extensions) == 0 {
		return nil
	}
	cloned := make(map[string]json.RawMessage, len(extensions))
	for name, raw := range extensions {
		if raw == nil {
			cloned[name] = nil
			continue
		}
		copied := make(json.RawMessage, len(raw))
		copy(copied, raw)
		cloned[name] = copied
	}
	return cloned
}

// ValidateExtensions validates opaque extension configuration sections using
// the supplied validators. Any non-null section without a registered validator
// fails explicitly so configured extensions never silently no-op.
func ValidateExtensions(extensions map[string]json.RawMessage, validators map[string]func(json.RawMessage) error) error {
	if len(extensions) == 0 {
		return nil
	}
	names := make([]string, 0, len(extensions))
	for name := range extensions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return errors.New("extensions keys must be non-empty and unpadded")
		}
		trimmed := bytes.TrimSpace(extensions[name])
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		if !json.Valid(trimmed) {
			return fmt.Errorf("extension config %q must be valid JSON", name)
		}
		validator := validators[name]
		if validator == nil {
			return fmt.Errorf("extension config %q is configured, but no extension handler is wired for it", name)
		}
		if err := validator(trimmed); err != nil {
			return fmt.Errorf("validate extension config %q: %w", name, err)
		}
	}
	return nil
}

func validateExtensionSyntax(extensions map[string]json.RawMessage) error {
	for name, raw := range extensions {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return errors.New("extensions keys must be non-empty and unpadded")
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		if !json.Valid(trimmed) {
			return fmt.Errorf("extension config %q must be valid JSON", name)
		}
	}
	return nil
}

func (c ProjectConfig) toConfig() Config {
	return Config{ProjectConfig: c}
}

// Validate checks the kernel host-supplied project configuration and confirms
// any extension sections contain valid JSON. Extension schemas are validated by
// their owning extensions via ValidateExtensions.
func (c ProjectConfig) Validate() error {
	config := c.toConfig()
	config.applyDefaults()
	return config.Validate()
}

// ValidateEmbedded validates the shared configuration shape before protocol binding.
func ValidateEmbedded(project ProjectConfig) error {
	config := project.toConfig()
	config.applyDefaults()
	if err := config.ModelConfig().ValidateStructure(); err != nil {
		return err
	}
	return config.validateRuntimeSettings()
}

// AttachmentLimits configures image attachments accepted by Core task input.
// Zero means there is no explicit project override; Core applies safe byte
// defaults to inline image data while leaving remote image URLs unchanged.
type AttachmentLimits struct {
	MaxFiles      int   `json:"maxFiles,omitempty"`
	MaxFileBytes  int64 `json:"maxFileBytes,omitempty"`
	MaxTotalBytes int64 `json:"maxTotalBytes,omitempty"`
}

// Resolved returns effective limits with default values applied.
func (l AttachmentLimits) Resolved() model.AttachmentLimits {
	maxFiles := l.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultAttachmentMaxFiles
	}
	maxFileBytes := l.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = DefaultAttachmentMaxFileBytes
	}
	maxTotalBytes := l.MaxTotalBytes
	if maxTotalBytes <= 0 {
		maxTotalBytes = DefaultAttachmentMaxTotalBytes
	}
	return model.AttachmentLimits{
		MaxFiles:      maxFiles,
		MaxFileBytes:  maxFileBytes,
		MaxTotalBytes: maxTotalBytes,
		Explicit:      l.MaxFileBytes > 0 || l.MaxTotalBytes > 0,
	}
}

// ImageMaxBytes returns the maximum byte limit for a single attachment image.
func (l AttachmentLimits) ImageMaxBytes() int64 {
	resolved := l.Resolved()
	return min(resolved.MaxFileBytes, resolved.MaxTotalBytes)
}

// Load reads and validates one project config file.
func Load(path string) (Config, error) {
	return load(path, true)
}

// load decodes and validates the project configuration. Hosts that provide
// model settings or providers defer model-catalog validation until those
// settings have been merged, while still validating project runtime settings.
// CheckLegacyFields detects removed top-level/runtime fields that moved into
// extensions and returns an actionable error pointing to lune migrate --config.
func CheckLegacyFields(data []byte, path string) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil
	}
	var moved []string
	if _, ok := top["mcpServers"]; ok {
		moved = append(moved, "mcpServers -> extensions.mcp")
	}
	if rawRuntime, ok := top["runtime"]; ok {
		var rt map[string]json.RawMessage
		if json.Unmarshal(rawRuntime, &rt) == nil {
			if _, ok := rt["maxTeamChildrenPerAgent"]; ok {
				moved = append(moved, "runtime.maxTeamChildrenPerAgent -> extensions.team.maxChildrenPerAgent")
			}
			if _, ok := rt["maxTeamDepth"]; ok {
				moved = append(moved, "runtime.maxTeamDepth -> extensions.team.maxDepth")
			}
			if _, ok := rt["commandOutputMaxLines"]; ok {
				moved = append(moved, "runtime.commandOutputMaxLines -> extensions.coding.commandOutputMaxLines")
			}
		}
	}
	if len(moved) == 0 {
		return nil
	}
	target := path
	if strings.TrimSpace(target) == "" {
		target = "<config.json>"
	}
	return fmt.Errorf("legacy config fields in %s moved to extensions (%s); run `lune migrate --config %s`", target, strings.Join(moved, ", "), target)
}

func load(path string, validateModelCatalog bool) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	var topLevel map[string]json.RawMessage
	topDecoder := json.NewDecoder(bytes.NewReader(data))
	if err := topDecoder.Decode(&topLevel); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if err := topDecoder.Decode(new(any)); err != io.EOF {
		return Config{}, fmt.Errorf("decode %s: expected one JSON object", path)
	}
	if _, nested := topLevel["runtime"]; !nested {
		return Config{}, fmt.Errorf("decode %s: expected the grouped models/runtime config format; update it using config.example.json", path)
	}
	if err := CheckLegacyFields(data, path); err != nil {
		return Config{}, err
	}
	project := DefaultProjectConfig()
	project.Runtime.AutoCompactThreshold = 0
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&project); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Config{}, fmt.Errorf("decode %s: expected one JSON object", path)
	}
	config := Config{ProjectConfig: project}
	config.applyDefaults()
	var validationErr error
	if validateModelCatalog {
		validationErr = config.Validate()
	} else {
		validationErr = config.validateRuntimeSettings()
	}
	if validationErr != nil {
		return Config{}, fmt.Errorf("validate %s: %w", path, validationErr)
	}
	return config, nil
}

func (c *Config) applyDefaults() {
	if c.Runtime.AutoCompact && c.Runtime.AutoCompactThreshold == 0 {
		c.Runtime.AutoCompactThreshold = DefaultAutoCompactThreshold
	}
}

func (c Config) Validate() error {
	if err := c.ModelConfig().Validate(); err != nil {
		return err
	}
	return c.validateRuntimeSettings()
}

func (c Config) validateRuntimeSettings() error {
	if err := validateExtensionSyntax(c.Extensions); err != nil {
		return err
	}
	if c.Runtime.MaxParallelAgents < 0 {
		return errors.New("runtime.maxParallelAgents must not be negative")
	}
	if c.Runtime.ContextWindow < 0 {
		return errors.New("runtime.contextWindow must not be negative")
	}
	if c.Runtime.ReserveOutputTokens < 0 {
		return errors.New("runtime.reserveOutputTokens must not be negative")
	}
	if c.Runtime.ContextWindow > 0 && c.Runtime.ReserveOutputTokens >= c.Runtime.ContextWindow {
		return errors.New("runtime.reserveOutputTokens must be smaller than runtime.contextWindow")
	}
	if math.IsNaN(c.Runtime.AutoCompactThreshold) || math.IsInf(c.Runtime.AutoCompactThreshold, 0) ||
		c.Runtime.AutoCompactThreshold < 0 || c.Runtime.AutoCompactThreshold > 1 {
		return errors.New("runtime.autoCompactThreshold must be between 0 and 1; 0 means unset")
	}
	if c.Attachments.MaxFiles < 0 {
		return errors.New("attachments.maxFiles must not be negative")
	}
	if c.Attachments.MaxFileBytes < 0 {
		return errors.New("attachments.maxFileBytes must not be negative")
	}
	if c.Attachments.MaxTotalBytes < 0 {
		return errors.New("attachments.maxTotalBytes must not be negative")
	}
	return nil
}

// ModelConfig returns the internal model catalog consumed by model providers.
func (c Config) ModelConfig() model.Config {
	providers := make(map[string]model.ProviderConfig, len(c.Models.Providers))
	for name, provider := range c.Models.Providers {
		providers[name] = model.ProviderConfig{
			Protocol: provider.Protocol, BaseURL: provider.BaseURL, APIKey: provider.APIKey,
			ServerCompaction: provider.ServerCompaction,
		}
	}
	return model.Config{
		Providers:         providers,
		Models:            c.Models.Profiles,
		DefaultModel:      c.Models.DefaultProfile,
		MaxParallelAgents: c.Runtime.MaxParallelAgents,
	}
}
