package runtime

import (
	"encoding/json"
)

// MigrateSessionPayload upgrades a persisted session JSON payload to the
// current Core session format while clearing provider-specific continuation state.
func MigrateSessionPayload(data json.RawMessage) (json.RawMessage, error) {
	var saved Session
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, err
	}
	saved, _, err := migrateSessionData(saved)
	if err != nil {
		return nil, err
	}
	// Rebuild provider state from the canonical conversation in the new engine.
	saved.ModelContext = nil
	saved.ModelContextKey = ""
	saved.AgentContext = nil
	return json.Marshal(saved)
}
