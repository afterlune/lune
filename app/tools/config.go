package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ConfigKey identifies the built-in toolset configuration section in ProjectConfig.Extensions.
const ConfigKey = "tools"

// Config holds configuration owned by the built-in toolset extension.
type Config struct {
	CommandOutputMaxLines int `json:"commandOutputMaxLines,omitempty"`
}

// DecodeConfig strictly decodes and validates the tools extension JSON section.
func DecodeConfig(raw json.RawMessage) (Config, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return Config{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode tools config: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Config{}, fmt.Errorf("decode tools config: expected one JSON object")
	}
	if cfg.CommandOutputMaxLines < 0 {
		return Config{}, errors.New("extensions.tools.commandOutputMaxLines must not be negative")
	}
	return cfg, nil
}

// EncodeConfig serializes built-in toolset config for ProjectConfig.Extensions.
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
