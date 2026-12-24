package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// SettingsExtension owns one namespace. Session validation and per-turn
// decoding are independent. At most one extension selects models and budgets.
type SettingsExtension struct {
	Key             string
	ValidateSession func(SessionSettings, ContextDefaults, map[string]ModelOption) error
	TurnRole        func(json.RawMessage) (string, error)
	ResolveTurn     func(SessionSettings, TurnSettingsIntent, ContextDefaults, map[string]ModelOption) (ResolvedTurnSettings, error)
}

type settingsComposition struct {
	entries  []SettingsExtension
	owners   map[string]SettingsExtension
	selector *SettingsExtension
}

// ComposeSettings validates ownership at startup. Per-turn roles are resolved
// in registration order before selecting the effective model and limits.
func ComposeSettings(entries ...SettingsExtension) (SessionSettingsResolver, error) {
	c := &settingsComposition{entries: slices.Clone(entries), owners: make(map[string]SettingsExtension, len(entries))}
	for _, e := range c.entries {
		if e.Key == "" || e.Key != strings.TrimSpace(e.Key) || e.ValidateSession == nil && e.TurnRole == nil && e.ResolveTurn == nil {
			return nil, fmt.Errorf("invalid settings extension %q", e.Key)
		}
		if _, exists := c.owners[e.Key]; exists {
			return nil, fmt.Errorf("duplicate settings owner for %q", e.Key)
		}
		if e.ResolveTurn != nil {
			if c.selector != nil {
				return nil, fmt.Errorf("conflicting model selectors %q and %q", c.selector.Key, e.Key)
			}
			c.selector = &e
		}
		c.owners[e.Key] = e
	}
	return c, nil
}

func (c *settingsComposition) Capabilities() []string { return []string{"namespaced-settings"} }

func (c *settingsComposition) validateOwners(values map[string]json.RawMessage, session bool) error {
	for _, key := range slices.Sorted(maps.Keys(values)) {
		raw := bytes.TrimSpace(values[key])
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		owner := c.owners[key]
		if session && owner.ValidateSession == nil {
			return fmt.Errorf("unknown session extension %q", key)
		}
		if !session && owner.TurnRole == nil {
			return fmt.Errorf("unknown turn extension %q", key)
		}
	}
	return nil
}

func (c *settingsComposition) ValidateSessionSettings(s SessionSettings, d ContextDefaults, profiles map[string]ModelOption) error {
	if err := c.validateOwners(s.Extensions, true); err != nil {
		return err
	}
	for _, e := range c.entries {
		if e.ValidateSession != nil {
			if err := e.ValidateSession(s, d, profiles); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *settingsComposition) ResolveTurnSettings(s SessionSettings, intent TurnSettingsIntent, d ContextDefaults, profiles map[string]ModelOption) (ResolvedTurnSettings, error) {
	if err := c.validateOwners(intent.Extensions, false); err != nil {
		return ResolvedTurnSettings{}, err
	}
	for _, e := range c.entries {
		raw := bytes.TrimSpace(intent.Extensions[e.Key])
		if e.TurnRole == nil || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		role, err := e.TurnRole(raw)
		if err != nil {
			return ResolvedTurnSettings{}, err
		}
		if role != "" {
			if intent.ExecutionRole != "" && intent.ExecutionRole != role {
				return ResolvedTurnSettings{}, fmt.Errorf("conflicting execution roles %q and %q", intent.ExecutionRole, role)
			}
			intent.ExecutionRole = role
		}
	}
	if c.selector != nil {
		return c.selector.ResolveTurn(s, intent, d, profiles)
	}
	return ResolvedTurnSettings{SessionSettings: s, Extensions: intent.Extensions}, nil
}
