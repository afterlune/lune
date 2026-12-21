package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ConfigKey identifies the team extension configuration section in ProjectConfig.Extensions.
const ConfigKey = "team"

// DefaultMaxDepth is used when MaxDepth is unset (0).
const DefaultMaxDepth = 2

// Config holds delegation tree limits owned by the team extension.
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

// DecodeConfig strictly decodes and validates the team extension JSON section.
func DecodeConfig(raw json.RawMessage) (Config, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return Config{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode team config: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Config{}, fmt.Errorf("decode team config: expected one JSON object")
	}
	if cfg.MaxChildrenPerAgent < 0 {
		return Config{}, errors.New("extensions.team.maxChildrenPerAgent must not be negative")
	}
	if cfg.MaxDepth < 0 {
		return Config{}, errors.New("extensions.team.maxDepth must not be negative")
	}
	return cfg, nil
}

// EncodeConfig serializes team config for ProjectConfig.Extensions.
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
