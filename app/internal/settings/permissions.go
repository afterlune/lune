package settings

import (
	"encoding/json"
	core "github.com/afterlune/lune/app/internal/host"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	"os"
	"path/filepath"
)

// PermissionPresets reads only the user config. A checkout cannot grant itself access.
func PermissionPresets(s core.SessionSettings) (core.PermissionMode, core.PermissionMode) {
	var cfg struct {
		Runtime    struct{ Permissions struct{ Normal, Plan string } }
		Extensions map[string]json.RawMessage
	}
	if dir, err := UserSettingsDirectory(); err == nil {
		if raw, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
			if json.Unmarshal(raw, &cfg) != nil {
				return core.PermissionReadOnly, core.PermissionReadOnly
			}
		}
	}
	pick := func(saved, configured string) core.PermissionMode {
		if saved == "" {
			saved = configured
		}
		switch mode := core.PermissionMode(saved); mode {
		case "":
			return core.PermissionWorkspace
		case core.PermissionReadOnly, core.PermissionWorkspace, core.PermissionFullAccess:
			return mode
		default:
			return core.PermissionReadOnly
		}
	}
	planMode := string(workflowplan.PreferredPermissionMode(s.Extensions))
	if planMode == "" {
		if planConfig, err := workflowplan.DecodeConfig(cfg.Extensions[workflowplan.ConfigKey]); err == nil {
			planMode = string(planConfig.PreferredPermissionMode)
		}
	}
	if planMode == "" {
		planMode = cfg.Runtime.Permissions.Plan
	}
	return pick(s.PermissionMode, cfg.Runtime.Permissions.Normal), pick(planMode, "")
}
