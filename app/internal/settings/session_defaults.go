package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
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
	digest := sha256.Sum256([]byte(workspace))
	return "session." + field + "@" + hex.EncodeToString(digest[:8])
}

// LastSessionSettings reads model, effort and role settings from one snapshot.
func (s *Store) LastSessionSettings(workspace string) (LastSessionSettings, error) {
	var last LastSessionSettings
	workspace, err := workspaceConfigKey(workspace)
	if err != nil {
		return last, err
	}
	var fast, orchestrator string
	err = s.db.QueryRow(`SELECT
    coalesce((SELECT value FROM app_settings WHERE key=?),''),
    coalesce((SELECT value FROM app_settings WHERE key=?),''),
    coalesce((SELECT value FROM app_settings WHERE key=?),''),
    coalesce((SELECT value FROM app_settings WHERE key=?),'')`,
		lastSessionKey(lastModelProfileField, workspace), lastSessionKey(lastReasoningEffortField, workspace),
		lastSessionKey(lastFastModeField, workspace), lastSessionKey("last_orchestrator", workspace),
	).Scan(&last.ModelProfile, &last.ReasoningEffort, &fast, &orchestrator)
	if err != nil {
		return LastSessionSettings{}, err
	}
	last.FastMode = fast == "1"
	if orchestrator != "" {
		if err := json.Unmarshal([]byte(orchestrator), &last.Orchestrator); err != nil {
			return LastSessionSettings{}, err
		}
	}
	return last, nil
}

// SaveLastSessionSettings publishes the draft defaults together so another
// terminal cannot pair a new profile with the previous reasoning effort.
func (s *Store) SaveLastSessionSettings(workspace string, last LastSessionSettings) error {
	workspace, err := workspaceConfigKey(workspace)
	if err != nil {
		return err
	}
	orchestrator, err := json.Marshal(last.Orchestrator)
	if err != nil {
		return err
	}
	fast := "0"
	if last.FastMode {
		fast = "1"
	}
	_, err = s.db.Exec(`INSERT INTO app_settings(key,value) VALUES (?,?),(?,?),(?,?),(?,?)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		lastSessionKey(lastModelProfileField, workspace), last.ModelProfile,
		lastSessionKey(lastReasoningEffortField, workspace), last.ReasoningEffort,
		lastSessionKey(lastFastModeField, workspace), fast,
		lastSessionKey("last_orchestrator", workspace), string(orchestrator))
	return err
}

// SaveModelChoice changes only the interactive model and effort. Fast mode belongs
// to a particular profile, and must not follow a switch to another provider.
func (s *Store) SaveModelChoice(workspace, profile, effort string) error {
	workspace, err := workspaceConfigKey(workspace)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key := lastSessionKey(lastModelProfileField, workspace)
	if _, err = tx.Exec(`UPDATE app_settings SET value='0' WHERE key=? AND NOT EXISTS
    (SELECT 1 FROM app_settings WHERE key=? AND value=?)`,
		lastSessionKey(lastFastModeField, workspace), key, profile); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO app_settings(key,value) VALUES (?,?),(?,?)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, profile, lastSessionKey(lastReasoningEffortField, workspace), effort); err != nil {
		return err
	}
	return tx.Commit()
}

// ResolveDraft applies a remembered choice only to a new interactive session.
// A profile is an exact identity, never a model name or a catalog position.
// Empty ModelProfile delegates to the validated project default.
func ResolveDraft(last LastSessionSettings, profiles []core.ModelOption) (LastSessionSettings, string) {
	if last.ReasoningEffort == "" {
		last.ReasoningEffort = DefaultReasoningEffort
	}
	if last.ModelProfile == "" {
		last.FastMode = false
		return last, ""
	}
	for _, p := range profiles {
		if p.Profile == last.ModelProfile {
			last.FastMode = last.FastMode && p.SupportsFastMode
			return last, ""
		}
	}
	last.ModelProfile, last.FastMode = "", false
	last.Orchestrator.Enabled = false
	return last, "The remembered model is unavailable. Using the project default."
}
