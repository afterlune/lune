package runtime

import (
	"encoding/json"
)

// MigrateSessionPayload upgrades a persisted session JSON payload to the
// current Core session format while clearing provider-specific continuation state.
func MigrateSessionPayload(data json.RawMessage) (json.RawMessage, error) {
	var legacy struct {
		Settings struct {
			Orchestrator json.RawMessage `json:"orchestrator"`
		} `json:"settings"`
	}
	_ = json.Unmarshal(data, &legacy)
	var saved Session
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, err
	}
	saved, _, err := migrateSessionDataWithLegacy(saved, legacy.Settings.Orchestrator)
	if err != nil {
		return nil, err
	}
	// Rebuild provider state from the canonical conversation in the new engine.
	saved.ModelContext = nil
	saved.ModelContextKey = ""
	saved.AgentContext = nil
	return json.Marshal(saved)
}
