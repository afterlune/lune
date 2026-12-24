package plan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host"
)

// SessionExtensions maps the Plan preference into opaque Core session state.
type sessionState struct {
	PreferredPermissionMode string `json:"preferred_permission_mode,omitempty"`
}

// PreferredPermissionMode returns the permission mode selected for Plan turns.
// Missing or malformed state is treated as unset by presentation callers.
func PreferredPermissionMode(extensions map[string]json.RawMessage) core.PermissionMode {
	raw := extensions[ExtensionKey]
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return ""
	}
	var state sessionState
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&state) != nil {
		return ""
	}
	return core.PermissionMode(strings.TrimSpace(state.PreferredPermissionMode))
}

// SetPreferredPermissionMode updates the Plan-owned session preference while
// preserving other extension state. An empty mode removes the payload.
func SetPreferredPermissionMode(extensions map[string]json.RawMessage, mode core.PermissionMode) (map[string]json.RawMessage, error) {
	rawMode := string(mode)
	trimmed := strings.TrimSpace(rawMode)
	if trimmed != rawMode {
		return extensions, errors.New("plan preferred permission mode must not be padded")
	}
	mode = core.PermissionMode(trimmed)
	if mode == "" {
		delete(extensions, ExtensionKey)
		if len(extensions) == 0 {
			extensions = nil
		}
		return extensions, nil
	}
	data, err := json.Marshal(sessionState{PreferredPermissionMode: string(mode)})
	if err != nil {
		return extensions, fmt.Errorf("encode plan session state: %w", err)
	}
	if extensions == nil {
		extensions = make(map[string]json.RawMessage)
	}
	extensions[ExtensionKey] = data
	return extensions, nil
}

// ValidateSessionExtensions validates the Plan-owned session state and rejects
// malformed payloads rather than silently dropping the preference.
func ValidateSessionExtensions(extensions map[string]json.RawMessage) error {
	raw, ok := extensions[ExtensionKey]
	if !ok {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	var state sessionState
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return fmt.Errorf("decode %s session extension: %w", ExtensionKey, err)
	}
	if decoder.Decode(new(any)) == nil {
		return fmt.Errorf("decode %s session extension: expected one JSON object", ExtensionKey)
	}
	if state.PreferredPermissionMode != strings.TrimSpace(state.PreferredPermissionMode) {
		return errors.New("plan preferred permission mode must not be padded")
	}
	return nil
}

// Settings binds Plan preferences and its per-turn role.
func Settings() core.SettingsExtension {
	return core.SettingsExtension{
		Key: ExtensionKey,
		ValidateSession: func(s core.SessionSettings, _ core.ContextDefaults, _ map[string]core.ModelOption) error {
			return ValidateSessionExtensions(s.Extensions)
		},
		TurnRole: func(raw json.RawMessage) (string, error) {
			active, err := decodeTurn(raw)
			if active {
				return "planning", err
			}
			return "", err
		},
	}
}
