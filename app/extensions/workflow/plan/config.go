package plan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"github.com/afterlune/lune/app/internal/host"
)

// ConfigKey identifies the Plan extension section in ProjectConfig.Extensions.
const ConfigKey = ExtensionKey

// Config contains host preferences owned by the Plan extension.
type Config struct {
	PreferredPermissionMode core.PermissionMode `json:"preferredPermissionMode,omitempty"`
}

// DecodeConfig strictly decodes the Plan extension configuration section.
func DecodeConfig(raw json.RawMessage) (Config, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return Config{}, nil
	}
	var cfg Config
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode %s config: %w", ConfigKey, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Config{}, fmt.Errorf("decode %s config: expected one JSON object", ConfigKey)
	}
	switch cfg.PreferredPermissionMode {
	case "", core.PermissionReadOnly, core.PermissionWorkspace, core.PermissionFullAccess:
		return cfg, nil
	default:
		return Config{}, fmt.Errorf("decode %s config: unsupported preferredPermissionMode %q", ConfigKey, cfg.PreferredPermissionMode)
	}
}
