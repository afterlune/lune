package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/afterlune/lune/app/extensions/subagent"
)

// LastSessionSettings holds the model choices a user expects to keep when the
// next session starts. Each session still stores its own settings; this is only
// the workspace-level memory of what was used last.
type LastSessionSettings struct {
	Orchestrator    subagent.OrchestratorSettings
	ModelProfile    string
	ReasoningEffort string
	FastMode        bool
}

const (
	lastModelProfileField    = "last_model_profile"
	lastReasoningEffortField = "last_reasoning_effort"
	lastFastModeField        = "last_fast_mode"
)

// lastSessionKey scopes a preference to one workspace so two projects can use
// different models without extra configuration.
func lastSessionKey(field, workspace string) string {
	trimmed := strings.ToLower(strings.TrimSpace(workspace))
	if trimmed == "" {
		return "session." + field
	}
	digest := sha256.Sum256([]byte(trimmed))
	return "session." + field + "@" + hex.EncodeToString(digest[:8])
}

// LastSessionSettings reads the workspace's remembered choices. Missing keys
// yield zero values so callers keep their existing defaults.
func (s *Store) LastSessionSettings(workspace string) (LastSessionSettings, error) {
	var last LastSessionSettings
	for _, entry := range []struct {
		field string
		apply func(string)
	}{
		{lastModelProfileField, func(value string) { last.ModelProfile = value }},
		{lastReasoningEffortField, func(value string) { last.ReasoningEffort = value }},
	} {
		value, found, err := s.setting(lastSessionKey(entry.field, workspace))
		if err != nil {
			return LastSessionSettings{}, err
		}
		if found {
			entry.apply(value)
		}
	}
	if value, found, err := s.setting(lastSessionKey(lastFastModeField, workspace)); err != nil {
		return LastSessionSettings{}, err
	} else if found {
		last.FastMode = value == "1"
	}
	if data, found, err := s.setting(lastSessionKey("last_orchestrator", workspace)); err != nil {
		return LastSessionSettings{}, err
	} else if found {
		if err := json.Unmarshal([]byte(data), &last.Orchestrator); err != nil {
			return LastSessionSettings{}, err
		}
	}
	return last, nil
}

// SaveLastSessionSettings records the choices for the next session in this
// workspace.
func (s *Store) SaveLastSessionSettings(workspace string, last LastSessionSettings) error {
	orchestrator, err := json.Marshal(last.Orchestrator)
	if err != nil {
		return err
	}
	fast := "0"
	if last.FastMode {
		fast = "1"
	}
	for _, entry := range []struct {
		field string
		value string
	}{
		{"last_orchestrator", string(orchestrator)},
		{lastModelProfileField, last.ModelProfile},
		{lastReasoningEffortField, last.ReasoningEffort},
		{lastFastModeField, fast},
	} {
		if err := s.saveSetting(lastSessionKey(entry.field, workspace), entry.value); err != nil {
			return err
		}
	}
	return nil
}
