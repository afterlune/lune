package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
)

// LastSessionSettings holds the model choices a user expects to keep when the
// next session starts. Each session still stores its own settings; this is only
// the workspace-level memory of the last opened session.
type LastSessionSettings struct {
	Orchestrator         subagent.OrchestratorSettings
	ModelProfile         string
	ReasoningEffort      string
	FastProfile          string
	ContextWindow        *int64
	MaxOutputTokens      *int64
	ReserveOutputTokens  *int64
	AutoCompact          *bool
	AutoCompactThreshold *float64
}

type storedContextBudget struct {
	ContextWindow        *int64   `json:"contextWindow,omitempty"`
	MaxOutputTokens      *int64   `json:"maxOutputTokens,omitempty"`
	ReserveOutputTokens  *int64   `json:"reserveOutputTokens,omitempty"`
	AutoCompact          *bool    `json:"autoCompact,omitempty"`
	AutoCompactThreshold *float64 `json:"autoCompactThreshold,omitempty"`
}

const (
	lastModelProfileField    = "last_model_profile"
	lastReasoningEffortField = "last_reasoning_effort"
	lastFastModeField        = "last_fast_mode"
	lastContextBudgetField   = "last_context_budget"
)

// lastSessionKey scopes a preference to one workspace so two projects can use
// different models without extra configuration.
func lastSessionKey(field, workspace string) string {
	digest := sha256.Sum256([]byte(workspace))
	return "session." + field + "@" + hex.EncodeToString(digest[:8])
}

// WorkspaceDefaults separates a standalone Web server from embedded clients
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
	var orchestrator, budget string
	err := s.db.QueryRow(`SELECT
    coalesce((SELECT value FROM app_settings WHERE key=?),''),
    coalesce((SELECT value FROM app_settings WHERE key=?),''),
    coalesce((SELECT value FROM app_settings WHERE key=?),''),
    coalesce((SELECT value FROM app_settings WHERE key=?),''),
    coalesce((SELECT value FROM app_settings WHERE key=?),'')`,
		lastSessionKey(lastModelProfileField, workspace), lastSessionKey(lastReasoningEffortField, workspace),
		lastSessionKey(lastFastModeField, workspace), lastSessionKey("last_orchestrator", workspace),
		lastSessionKey(lastContextBudgetField, workspace),
	).Scan(&last.ModelProfile, &last.ReasoningEffort, &last.FastProfile, &orchestrator, &budget)
	if err != nil {
		return LastSessionSettings{}, err
	}

	if orchestrator != "" {
		if err := json.Unmarshal([]byte(orchestrator), &last.Orchestrator); err != nil {
			return LastSessionSettings{}, err
		}
	}
	if budget != "" {
		var parsed storedContextBudget
		if err := json.Unmarshal([]byte(budget), &parsed); err != nil {
			return LastSessionSettings{}, err
		}
		last.ContextWindow = parsed.ContextWindow
		last.MaxOutputTokens = parsed.MaxOutputTokens
		last.ReserveOutputTokens = parsed.ReserveOutputTokens
		last.AutoCompact = parsed.AutoCompact
		last.AutoCompactThreshold = parsed.AutoCompactThreshold
	}
	return last, nil
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneFloat64Ptr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func marshalContextBudget(s core.SessionSettings) (string, error) {
	raw, err := json.Marshal(storedContextBudget{
		ContextWindow:        s.ContextWindow,
		MaxOutputTokens:      s.MaxOutputTokens,
		ReserveOutputTokens:  s.ReserveOutputTokens,
		AutoCompact:          s.AutoCompact,
		AutoCompactThreshold: s.AutoCompactThreshold,
	})
	return string(raw), err
}

// RememberSession persists the complete non-permission preferences of the last
// opened session in one transaction. Permissions and approvals are never stored.
func (p WorkspaceDefaults) RememberSession(saved core.SessionSettings) error {
	orch, err := subagent.OrchestratorFromSession(saved)
	if err != nil {
		return err
	}
	orchJSON, err := json.Marshal(orch)
	if err != nil {
		return err
	}
	budgetJSON, err := marshalContextBudget(saved)
	if err != nil {
		return err
	}
	fast := ""
	if saved.FastMode && saved.ModelProfile != "" {
		fast = saved.ModelProfile
	}
	tx, err := p.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	upsert := func(field, value string) error {
		_, err := tx.Exec(`INSERT INTO app_settings(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			lastSessionKey(field, p.key), value)
		return err
	}
	if err := upsert(lastModelProfileField, saved.ModelProfile); err != nil {
		return err
	}
	if err := upsert(lastReasoningEffortField, StoredEffort(saved.ReasoningEffort)); err != nil {
		return err
	}
	if err := upsert(lastFastModeField, fast); err != nil {
		return err
	}
	hasRoles := orch.Planning.Profile != "" || orch.Execution.Profile != "" || orch.Subagent.Profile != ""
	if orch.Enabled && hasRoles {
		if err := upsert("last_orchestrator", string(orchJSON)); err != nil {
			return err
		}
	} else {
		// Opening a single-model session or switching to single mode disables
		// auto-enabling orchestrator on /new without discarding the saved role presets.
		res, err := tx.Exec(`UPDATE app_settings SET value=json_remove(value,'$.enabled') WHERE key=?`, lastSessionKey("last_orchestrator", p.key))
		if err != nil {
			return err
		}
		if rows, err := res.RowsAffected(); err == nil && rows == 0 && hasRoles {
			if err := upsert("last_orchestrator", string(orchJSON)); err != nil {
				return err
			}
		}
	}
	if err := upsert(lastContextBudgetField, budgetJSON); err != nil {
		return err
	}
	return tx.Commit()
}

// SetBudget saves the workspace's last-used context/output/compaction overrides.
func (p WorkspaceDefaults) SetBudget(saved core.SessionSettings) error {
	budgetJSON, err := marshalContextBudget(saved)
	if err != nil {
		return err
	}
	return p.store.saveSetting(lastSessionKey(lastContextBudgetField, p.key), budgetJSON)
}

// SelectModelWithBudget atomically updates the selected model and budget overrides.
func (p WorkspaceDefaults) SelectModelWithBudget(profile string, budget core.SessionSettings) error {
	if profile == "" {
		return errors.New("model profile is required")
	}
	budgetJSON, err := marshalContextBudget(budget)
	if err != nil {
		return err
	}
	tx, err := p.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE app_settings SET value=json_remove(value,'$.enabled') WHERE key=?`, lastSessionKey("last_orchestrator", p.key)); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM app_settings WHERE key=? AND value<>?`, lastSessionKey(lastFastModeField, p.key), profile); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO app_settings(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, lastSessionKey(lastModelProfileField, p.key), profile); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO app_settings(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, lastSessionKey(lastContextBudgetField, p.key), budgetJSON); err != nil {
		return err
	}
	return tx.Commit()
}

// A workspace write targets one user action. Model and effort are independent,
// including when an old session or another process changes a preference.
var ErrPreferenceConflict = errors.New("workspace preference changed, reload before editing it")

func (p WorkspaceDefaults) SetEffort(effort string) error {
	return p.store.saveSetting(lastSessionKey(lastReasoningEffortField, p.key), StoredEffort(effort))
}

func (p WorkspaceDefaults) SelectModel(profile string) error {
	if profile == "" {
		return errors.New("model profile is required")
	}
	tx, err := p.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE app_settings SET value=json_remove(value,'$.enabled') WHERE key=?`, lastSessionKey("last_orchestrator", p.key)); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM app_settings WHERE key=? AND value<>?`, lastSessionKey(lastFastModeField, p.key), profile); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO app_settings(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, lastSessionKey(lastModelProfileField, p.key), profile); err != nil {
		return err
	}
	return tx.Commit()
}

// Fast belongs to the model that was selected when the action started.
// Do not pin an implicit project default just because Fast was toggled.
func (p WorkspaceDefaults) SetFast(profile, projectDefault string, enabled bool) error {
	if profile == "" {
		return errors.New("model profile is required")
	}
	value := ""
	if enabled {
		value = profile
	}
	return p.conditionalWrite(lastFastModeField, value, lastModelProfileField, projectDefault, profile)
}

// Compare the role document the editor observed, independently of the model,
// Fast and effort rows. This also fences a concurrent switch to single mode.
func (p WorkspaceDefaults) SetRoles(before, next subagent.OrchestratorSettings) error {
	prev, err := json.Marshal(before)
	if err != nil {
		return err
	}
	value, err := json.Marshal(next)
	if err != nil {
		return err
	}
	empty, _ := json.Marshal(subagent.OrchestratorSettings{})
	return p.conditionalWrite("last_orchestrator", string(value), "last_orchestrator", string(empty), string(prev))
}

func (p WorkspaceDefaults) conditionalWrite(field, value, guard, fallback, want string) error {
	res, err := p.store.db.Exec(`INSERT INTO app_settings(key,value)
 SELECT ?,? WHERE coalesce((SELECT value FROM app_settings WHERE key=?),?)=?
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		lastSessionKey(field, p.key), value, lastSessionKey(guard, p.key), fallback, want)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrPreferenceConflict
	}
	return err
}

// ResolveDraft applies a remembered choice only to a new interactive session.
// A profile is an exact identity, never a model name or a catalog position.
// Empty ModelProfile delegates to the validated project default.
func ResolveDraft(last LastSessionSettings, profiles []core.ModelOption, projectDefault string) (LastSessionSettings, string) {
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
		last.ContextWindow = nil
		last.MaxOutputTokens = nil
		notice = "The remembered model is unavailable. Using the project default."
	}
	if last.ModelProfile == "" {
		p, ok = find(projectDefault)
	}
	if !ok || !p.SupportsFastMode || p.Profile != last.FastProfile {
		last.FastProfile = ""
	}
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
	result := core.SessionSettings{
		ModelProfile:         last.ModelProfile,
		ReasoningEffort:      last.ReasoningEffort,
		FastMode:             last.FastProfile != "",
		ContextWindow:        cloneInt64Ptr(last.ContextWindow),
		MaxOutputTokens:      cloneInt64Ptr(last.MaxOutputTokens),
		ReserveOutputTokens:  cloneInt64Ptr(last.ReserveOutputTokens),
		AutoCompact:          cloneBoolPtr(last.AutoCompact),
		AutoCompactThreshold: cloneFloat64Ptr(last.AutoCompactThreshold),
	}
	err := subagent.SetOrchestratorOnSession(&result, last.Orchestrator)
	return result, err
}
