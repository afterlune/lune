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

// WorkspaceDefaults separates a standalone Web server from a local service
// even when they share a settings database.
type WorkspaceDefaults struct {
	store *Store
	key   string
}

func (s *Store) WorkspaceDefaults(workspace string, independent bool) (WorkspaceDefaults, error) {
	key, err := workspaceConfigKey(workspace)
	if err != nil {
		return WorkspaceDefaults{}, err
	}
	if independent {
		key = "web\x00" + key
	}
	return WorkspaceDefaults{s, key}, nil
}

// An absent preference inherits the host initial effort. Explicit Auto is
// stored distinctly, then resolved to the protocol's omitted effort.
func StoredEffort(effort string) string {
	if effort == "" {
		return "auto"
	}
	return effort
}

// LastSessionSettings reads model, effort and role settings from one snapshot.
func (s *Store) LastSessionSettings(workspace string) (LastSessionSettings, error) {
	prefs, err := s.WorkspaceDefaults(workspace, false)
	if err != nil {
		return LastSessionSettings{}, err
	}
	return prefs.Load()
}

func (p WorkspaceDefaults) Load() (LastSessionSettings, error) {
	s, workspace := p.store, p.key
	var last LastSessionSettings
	var fast, orchestrator string
	err := s.db.QueryRow(`SELECT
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
		lastSessionKey(lastReasoningEffortField, workspace), StoredEffort(last.ReasoningEffort),
		lastSessionKey(lastFastModeField, workspace), fast,
		lastSessionKey("last_orchestrator", workspace), string(orchestrator))
	return err
}

// SaveModelChoice explicitly selects one model, keeping disabled role presets.
func (s *Store) SaveModelChoice(workspace, profile, effort string) error {
	prefs, err := s.WorkspaceDefaults(workspace, false)
	if err != nil {
		return err
	}
	return prefs.Save(profile, effort)
}

// Save changes only the effort when profile is empty. Do not overwrite
// another client's newer model or revive a role from a stale draft.
func (p WorkspaceDefaults) Save(profile, effort string) error {
	s, workspace := p.store, p.key
	effort = StoredEffort(effort)
	if profile == "" {
		return s.saveSetting(lastSessionKey(lastReasoningEffortField, workspace), effort)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE app_settings SET value=json_remove(value,'$.enabled') WHERE key=?`, lastSessionKey("last_orchestrator", workspace)); err != nil {
		return err
	}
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
	switch last.ReasoningEffort {
	case "":
		last.ReasoningEffort = DefaultReasoningEffort
	case "auto":
		last.ReasoningEffort = ""
	}
	find := func(id string) (core.ModelOption, bool) {
		for _, p := range profiles {
			if p.Profile == id {
				return p, true
			}
		}
		return core.ModelOption{}, false
	}
	var notice string
	p, ok := find(last.ModelProfile)
	if !ok && last.ModelProfile != "" {
		last.ModelProfile = ""
		notice = "The remembered model is unavailable. Using the project default."
	}
	last.FastMode = ok && last.FastMode && p.SupportsFastMode
	if o := last.Orchestrator; o.Enabled {
		for _, role := range []subagent.RoleModel{o.Planning, o.Execution, o.Subagent} {
			if _, available := find(role.Profile); !available {
				last.Orchestrator.Enabled = false
				notice = "A role model is unavailable. Orchestrator is off for this session. Using the single model."
				break
			}
		}
	}
	return last, notice
}

// Draft returns only interactive model settings. No permission is inherited.
func (last LastSessionSettings) Draft() (core.SessionSettings, error) {
	result := core.SessionSettings{ModelProfile: last.ModelProfile, ReasoningEffort: last.ReasoningEffort, FastMode: last.FastMode}
	err := subagent.SetOrchestratorOnSession(&result, last.Orchestrator)
	return result, err
}
