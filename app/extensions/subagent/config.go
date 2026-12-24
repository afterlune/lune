package subagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ConfigKey identifies the subagent extension configuration section in ProjectConfig.Extensions.
const ConfigKey = "subagent"

// DefaultMaxDepth is used when MaxDepth is unset (0).
const DefaultMaxDepth = 2

// Config holds delegation tree limits owned by the subagent extension.
type Config struct {
	MaxChildrenPerAgent int `json:"maxChildrenPerAgent,omitempty"`
	MaxDepth            int `json:"maxDepth,omitempty"`
}

// EffectiveDepth returns MaxDepth or DefaultMaxDepth when zero.
func (c Config) EffectiveDepth() int {
	if c.MaxDepth <= 0 {
		return DefaultMaxDepth
	}
	return c.MaxDepth
}

// DecodeConfig strictly decodes and validates the subagent extension JSON section.
func DecodeConfig(raw json.RawMessage) (Config, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return Config{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode subagent config: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Config{}, fmt.Errorf("decode subagent config: expected one JSON object")
	}
	if cfg.MaxChildrenPerAgent < 0 {
		return Config{}, errors.New("extensions.subagent.maxChildrenPerAgent must not be negative")
	}
	if cfg.MaxDepth < 0 {
		return Config{}, errors.New("extensions.subagent.maxDepth must not be negative")
	}
	return cfg, nil
}

// EncodeConfig serializes subagent config for ProjectConfig.Extensions.
func EncodeConfig(cfg Config) (json.RawMessage, error) {
	if cfg == (Config{}) {
		return nil, nil
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// EffectiveChildren limits the total number of children per parent turn.
func (c Config) EffectiveChildren() int {
	if c.MaxChildrenPerAgent == 0 {
		return 4
	}
	return c.MaxChildrenPerAgent
}

// ResolveConfig combines the project limits with explicit host defaults.
// A replacement tool owns its own delegation limits.
func ResolveConfig(raw json.RawMessage, defaults *Config, overridden bool) (Config, error) {
	raw = bytes.TrimSpace(raw)
	if overridden || defaults == nil && (len(raw) == 0 || string(raw) == "null") {
		return Config{}, nil
	}
	cfg, err := DecodeConfig(raw)
	if err != nil {
		return Config{}, err
	}
	if defaults != nil {
		if defaults.MaxDepth < 0 || defaults.MaxChildrenPerAgent < 0 {
			return Config{}, errors.New("invalid subagent limits")
		}
		if cfg.MaxDepth == 0 {
			cfg.MaxDepth = defaults.MaxDepth
		}
		if cfg.MaxChildrenPerAgent == 0 {
			cfg.MaxChildrenPerAgent = defaults.MaxChildrenPerAgent
		}
	}
	cfg.MaxDepth = cfg.EffectiveDepth()
	cfg.MaxChildrenPerAgent = cfg.EffectiveChildren()
	return cfg, nil
}
